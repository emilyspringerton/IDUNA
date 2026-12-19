// Package shankpit implements the real, SQLite-backed SHANKPIT NOCK level editor store (v0,
// EMILY/BACKLOG.md SECTION 459, founder real-time: "so v0 it and start working dont worry about
// the current levels lets just go full level select brawlpit repo exact model for now").
//
// A real, standalone-row CRUD store, mirroring internal/brawlpit.LevelStore's own established
// shape field-for-field (list/create/get/update/rename/clone/delete/export, one row per level, no
// single "master" with derived views) -- kept in its own package rather than folded into
// internal/nock itself, same design principle that already keeps NOCK un-coupled from any one
// specific game's concepts, and kept separate from internal/brawlpit since this is a different
// game's own domain object, not a variant of BRAWLPIT's 2D Platform2D.
//
// Wall is the EXACT real shape SHANKPIT/packages/map/map.h's own `Wall` struct already defines --
// center x/y/z, FULL extents sx/sy/sz (packages/map/map.c's own collision code computes bounds as
// center +/- size/2, confirmed by reading that file directly, not assumed), r/g/b as a real
// OpenGL-convention [0,1] color (every existing glColor3f/glColor4f call in this monorepo's own
// SHANKPIT client uses that same range), plus friction. See
// migrations/truestore/202609140001_shankpit_levels.sql for the real schema.
package shankpit

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Wall mirrors SHANKPIT's own real Wall struct field-for-field (json tags match map.h's own real
// field names exactly, not Go convention, so a level exported from here is byte-for-byte what
// GameMap's own native loader already expects once wired up).
type Wall struct {
	ID       int     `json:"id"`
	X        float64 `json:"x"`
	Y        float64 `json:"y"`
	Z        float64 `json:"z"`
	SX       float64 `json:"sx"`
	SY       float64 `json:"sy"`
	SZ       float64 `json:"sz"`
	R        float64 `json:"r"`
	G        float64 `json:"g"`
	B        float64 `json:"b"`
	Friction float64 `json:"friction"`
	// Material (S459-16, founder real-time: "i would get a lot of value from being able to change
	// their texture - i think it makes sense to abstract into material first" / "the default
	// material is brick"). A plain name resolved against shankpit_materials at export time (see
	// materialsForExport) -- empty means DefaultMaterialName ("brick"), matching every pre-
	// S459-16 level's own real, existing walls_json rows (which have no "material" key at all)
	// without needing a migration to backfill them.
	Material string `json:"material,omitempty"`
	// Name (S490, founder real-time: "theres no way to find a lost cube if you put it inside a
	// big cube etc... i just need a list of the cubes and the ability to name them"). Purely an
	// authoring convenience -- the native game client has no use for it at all, but reuses the
	// exact same Wall struct ExportDoc.Walls already exports verbatim, so this rides along for
	// free. Safe and harmless there: level_boxes.h's own hand-rolled JSON scanner only extracts
	// keys it explicitly looks up (level_boxes_find_key), silently ignoring any other key --
	// same purely-additive precedent Material/Friction above already established.
	Name string `json:"name,omitempty"`
	// RotX/RotY/RotZ (founder real-time, 2026-10-04: "nock level editor needs rotate"): Euler
	// degrees (three.js XYZ order) about the cube's own center. Zero/absent = axis-aligned, so every
	// pre-existing level is unchanged. The native client's physics is AABB-only and ignores these
	// keys today (level_boxes.h skips unknown keys), so rotation is authored + stored + round-tripped
	// here first; native render/collision support is a separate follow-up.
	RotX float64 `json:"rot_x,omitempty"`
	RotY float64 `json:"rot_y,omitempty"`
	RotZ float64 `json:"rot_z,omitempty"`
	// Ramp (founder real-time, 2026-10-04: "check a box on a cube to turn it into a ramp ... still a
	// cube behind the scenes"): the data stays a plain box; the native client renders and collides it
	// as a wedge whose slope rises toward the cube's local +Z (aim it with rot_y). Walls with Ramp or a
	// non-zero rotation take the native client's oriented-box path (packages/common/obb.h).
	Ramp bool `json:"ramp,omitempty"`
	// Mesh / NormalMap / LodBias (founder real-time, 2026-11-28: "override the mesh of a cube with the normal map baking and
	// LOD ... add meshes and normal maps via NOCK tools"): a SKIN for this cube. The cube stays the collision authority; the native
	// client draws the baked glTF (SHANKPIT packages/world/mesh_asset.h) scaled to the cube's extents instead of the plain box.
	// Mesh / NormalMap are asset ids (a bare [A-Za-z0-9_.-] token, validated below: they end up in a URL and a filename); LodBias
	// shifts the distance-picked LOD (+1 one level coarser, -1 finer). All empty/zero = the plain box, so every existing level is unchanged.
	Mesh      string `json:"mesh,omitempty"`
	NormalMap string `json:"normal_map,omitempty"`
	LodBias   int    `json:"lod_bias,omitempty"`
	// StyleID -- the cube style (style_store.go) this cube follows; 0 = none. GetLevel overlays the
	// style's current material/colour/friction, so editing a style restyles every cube using it.
	StyleID int64 `json:"style_id,omitempty"`
}

// eulerMat builds the 3x3 rotation matrix for three.js 'XYZ' Euler degrees (R = Rx*Ry*Rz) and
// matEuler inverts it (three.js setFromRotationMatrix, XYZ), so a nested object's Y rotation can
// be composed onto a child wall's own free rotation without losing it.
func eulerMat(rxd, ryd, rzd float64) [3][3]float64 {
	k := math.Pi / 180
	cx, sx := math.Cos(rxd*k), math.Sin(rxd*k)
	cy, sy := math.Cos(ryd*k), math.Sin(ryd*k)
	cz, sz := math.Cos(rzd*k), math.Sin(rzd*k)
	return [3][3]float64{
		{cy * cz, -cy * sz, sy},
		{cx*sz + sx*sy*cz, cx*cz - sx*sy*sz, -sx * cy},
		{sx*sz - cx*sy*cz, sx*cz + cx*sy*sz, cx * cy},
	}
}

func matEuler(m [3][3]float64) (rx, ry, rz float64) {
	y := math.Asin(math.Max(-1, math.Min(1, m[0][2])))
	var x, z float64
	if math.Abs(m[0][2]) < 0.9999999 {
		x = math.Atan2(-m[1][2], m[2][2])
		z = math.Atan2(-m[0][1], m[0][0])
	} else {
		x = math.Atan2(m[2][1], m[1][1])
	}
	r := func(v float64) float64 { return math.Round(v*180/math.Pi*100) / 100 }
	return r(x) + 0, r(y) + 0, r(z) + 0
}

// carryOrientation copies a child wall's rotation/ramp onto its flattened world copy. Axis-aligned
// non-ramp walls are untouched (the caller's 90-degree size swap already handled them); an oriented
// wall keeps its own sx/sz (the swap is only valid for AABBs) and gets the parent's Y rotation
// composed onto its Euler angles.
func carryOrientation(src Wall, dst *Wall, worldRotY int) {
	dst.Mesh, dst.NormalMap, dst.LodBias = src.Mesh, src.NormalMap, src.LodBias // a widget's skinned cube stays skinned once flattened into a level
	if src.RotX == 0 && src.RotY == 0 && src.RotZ == 0 && !src.Ramp {
		return
	}
	dst.SX, dst.SZ = src.SX, src.SZ
	dst.Ramp = src.Ramp
	rw := eulerMat(0, float64(worldRotY), 0)
	rl := eulerMat(src.RotX, src.RotY, src.RotZ)
	var m [3][3]float64
	for i := 0; i < 3; i++ {
		for j := 0; j < 3; j++ {
			for k := 0; k < 3; k++ {
				m[i][j] += rw[i][k] * rl[k][j]
			}
		}
	}
	dst.RotX, dst.RotY, dst.RotZ = matEuler(m)
}

// LevelObject is a level placed as a child object inside another level -- the "map" primitive,
// founder real-time: "i have this level 2222 - already i want to use it as an object - the whole
// level ... a map is a composition of levels" then, same session: "really a level and a map is
// the same thing - its like a smart document in photoshop where you have like a photoshop doc in
// a photoshop doc." There is no separate Map type -- any level can hold objects, each one a
// reference to another level. RotY is snapped to one of {0, 90, 180, 270} (founder: "snap rotate
// 90 degree turns is good for now"). PlaneVisible/PlaneSolid are real, stored, forward-compatible
// per-instance overrides for the referenced level's own ground plane, but Export's own
// flattenObjects does not act on them yet (both default false, matching "DEFAULTS TO OFF") -- see
// that function's own doc comment for the real, honest, not-yet-built reason why.
type LevelObject struct {
	ID         int   `json:"id"`
	RefLevelID int64 `json:"ref_level_id,omitempty"`
	// RefWidgetID (S482, founder real-time: "i dont want to make doors be levels please - make
	// widget or something") -- exactly one of RefLevelID/RefWidgetID is ever set (validateObjects
	// enforces this), never both. A widget-referencing object composes only that widget's own
	// walls/doors (Widget has no dimension, no ground plane, no Objects of its own) -- see
	// flattenObjects' own widget branch. PlaneVisible/PlaneSolid below are meaningless for a
	// widget reference (a widget has no ground plane at all) and are simply ignored, not
	// validated, when RefWidgetID is set.
	RefWidgetID  int64   `json:"ref_widget_id,omitempty"`
	X            float64 `json:"x"`
	Y            float64 `json:"y"`
	Z            float64 `json:"z"`
	RotY         int     `json:"rot_y"`
	PlaneVisible bool    `json:"plane_visible"`
	PlaneSolid   bool    `json:"plane_solid"`
}

// Spawner is a real, author-placed spawn point (S459-58, founder real-time: "add spawners to
// nock so we can add spawners for ffa" / "actual make them team based but fall back to ffa" /
// "call it red team and blue team"). Team uses SHANKPIT's own real, live TDMB_RED_TEAM=0 /
// TDMB_BLUE_TEAM=1 convention (packages/simulation/local_game.h, confirmed by grep, not assumed)
// so a spawner exported from here needs no translation on the native side; TeamFFA (-1) is the
// real "no team / any team" sentinel -- an FFA-tagged spawner is used for FFA matches and as the
// real fallback when a team match has no spawner for the player's own team. Yaw is stored in
// degrees (matching LevelObject's own RotY convention of whole-number degrees, not radians) so
// the level editor's UI can show a plain, human number.
type Spawner struct {
	ID   int     `json:"id"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	Z    float64 `json:"z"`
	Yaw  float64 `json:"yaw"`
	Team int     `json:"team"` // -1 = FFA/any team, 0 = Red Team, 1 = Blue Team
}

const (
	SpawnerTeamFFA  = -1
	SpawnerTeamRed  = 0
	SpawnerTeamBlue = 1
)

// Door is a real, author-attached scriptable door (Story System Phase 1, SHANKPIT/docs/
// STORY_SYSTEM_NORTHSTAR.md Part 2 -- founder real-time, 2026-09-17: "how do i put doors in my
// levels?"). WallID references a Wall.ID from THIS SAME level's own root Walls array -- never a
// wall contributed by a nested composed object, matching flattenObjects' own already-established
// "only the root level's own X reaches the native client" scope limit for ground planes.
// ScriptID references a nock_door_scripts row (internal/nock's own DoorScript repository,
// S459-81/82) -- resolved to that repository's real public download URL at Export time (see
// doorsForExport), never stored here directly, so a script can be edited/regenerated in place
// without needing every level that uses it to be re-saved.
type Door struct {
	ID       int   `json:"id"`
	WallID   int   `json:"wall_id"`
	ScriptID int64 `json:"script_id"`
}

// MaxDoors mirrors SHANKPIT's own real LEVEL_BOXES_MAX_DOORS (packages/world/level_boxes.h) --
// kept in exact sync so a level saved here can never exceed what the native LevelDoor array can
// actually hold, same real reason MaxWalls/MaxSpawners exist.
const MaxDoors = 16

// validateDoors checks structural bounds and that every door's own wall_id is real -- a door
// referencing a wall that was since deleted (or never existed) is rejected at save time here
// rather than silently dropped later at Export, matching validateObjects' own "self-reference
// caught immediately" discipline (deeper/derived issues, like a since-deleted script_id, are a
// real, separate, deliberately deferred check -- see doorsForExport's own doc comment).
func validateDoors(doors []Door, walls []Wall) error {
	if len(doors) > MaxDoors {
		return fmt.Errorf("shankpit: too many doors (%d, max %d -- SHANKPIT's own native LevelDoor array can't hold more)", len(doors), MaxDoors)
	}
	wallIDs := make(map[int]bool, len(walls))
	for _, w := range walls {
		wallIDs[w.ID] = true
	}
	for i, d := range doors {
		if !wallIDs[d.WallID] {
			return fmt.Errorf("shankpit: door %d references wall_id %d, which is not one of this level's own root walls", i, d.WallID)
		}
	}
	return nil
}

// NavNode is a real, author-placed waypoint/cover node (S461-01/S464 -- founder real-time: "we
// are going to need a waypoint system in the levels and maps northstar it" / "continue filling
// in the gaps in our level editor"). Mirrors SHANKPIT's own real AINavNode field-for-field
// (packages/simulation/ai_nav.h): x/y/z, IsCover + a CoverDir unit vector (the direction FROM
// the node AWAY FROM the obstacle providing cover -- see ai_nav.h's own doc comment for the real
// dot-product test this feeds). NeighborIDs references OTHER NavNode.ID values within the SAME
// level -- resolved into real 0-based array positions only at Export time (navNodesForExport),
// same real "author-facing id vs. native array position" split Door's own WallID/box_index
// already established.
type NavNode struct {
	ID          int     `json:"id"`
	X           float64 `json:"x"`
	Y           float64 `json:"y"`
	Z           float64 `json:"z"`
	IsCover     bool    `json:"is_cover"`
	CoverDirX   float64 `json:"cover_dir_x"`
	CoverDirZ   float64 `json:"cover_dir_z"`
	NeighborIDs []int   `json:"neighbor_ids"`
}

// MaxNavNodes/MaxNavNeighbors mirror SHANKPIT's own real AI_NAV_MAX_NODES/AI_NAV_MAX_NEIGHBORS
// (packages/simulation/ai_nav.h) -- kept in exact sync so a level saved here can never exceed
// what the native AINavGraph can actually hold.
const MaxNavNodes = 32
const MaxNavNeighbors = 4

// validateNavNodes checks structural bounds and that every node's own neighbor_ids resolve to
// real nodes within this same level -- a node referencing an unknown/deleted neighbor is
// rejected at save time here, same real "caught immediately" discipline validateDoors already
// established, rather than silently dropped later at Export.
func validateNavNodes(nodes []NavNode) error {
	if len(nodes) > MaxNavNodes {
		return fmt.Errorf("shankpit: too many nav nodes (%d, max %d -- SHANKPIT's own native AINavGraph can't hold more)", len(nodes), MaxNavNodes)
	}
	ids := make(map[int]bool, len(nodes))
	for _, n := range nodes {
		ids[n.ID] = true
	}
	for i, n := range nodes {
		if len(n.NeighborIDs) > MaxNavNeighbors {
			return fmt.Errorf("shankpit: nav node %d has too many neighbors (%d, max %d)", i, len(n.NeighborIDs), MaxNavNeighbors)
		}
		for _, nid := range n.NeighborIDs {
			if !ids[nid] {
				return fmt.Errorf("shankpit: nav node %d references neighbor_id %d, which is not one of this level's own nav nodes", i, nid)
			}
		}
	}
	return nil
}

// Character is a real, author-placed story_ai NPC (S467, STORY_SYSTEM_NORTHSTAR.md Phase 2's own
// "character" kind -- founder real-time: "continue filling in the gaps in our level editor
// scriptable env characters etc"). Role is the same integer AIRole value SHANKPIT's own
// story_ai_spawn_enemy already takes (packages/simulation/story_ai.h) -- this store has no
// simulation-layer dependency, same real "flat data, validated by the consumer" boundary
// Wall/Door/NavNode already hold themselves to. Unlike Door/NavNode, a character has no
// cross-reference to validate at all -- the simplest of the four scriptable object kinds shipped
// so far.
type Character struct {
	ID   int `json:"id"`
	Role int `json:"role"`
	// Kit (S492, founder real-time: "i have no control over what that is as the designer") --
	// which of the 5 real robot models (packages/goldenband glTF kits) this character renders
	// as, completely decoupled from Role (behavior). AIKitAuto (the Go zero value, so every
	// pre-S492 character with no "kit" key in its stored JSON decodes to this unchanged) keeps
	// SHANKPIT's existing connection-order round-robin / witness_ai role-based pick exactly as
	// it was. Kept in sync BY HAND with SHANKPIT's own AIKit enum (packages/simulation/
	// story_ai.h) and PlayerState.forced_kit's wire encoding -- same established cross-language
	// convention Role's own AIRole values already use.
	Kit int     `json:"kit"`
	X   float64 `json:"x"`
	Y   float64 `json:"y"`
	Z   float64 `json:"z"`
}

// MaxCharacters mirrors SHANKPIT's own real STORY_AI_MAX (packages/simulation/story_ai.h).
const MaxCharacters = 16

// Real AIRole values, hand-kept in sync with SHANKPIT's own C enum
// (packages/simulation/story_ai.h) -- no shared header exists across this Go/C boundary, same
// established convention SHANKPIT_GRID_CELL_SIZE/LEVEL_BOXES_MAX_NAV_NEIGHBORS already use
// elsewhere in this same file/repo pair.
const (
	AIRoleRiftHound         = 0
	AIRoleShamblerTrooper   = 1
	AIRoleGoreBrute         = 2
	AIRoleStoryAlly         = 3
	AIRoleGuard             = 4
	AIRoleStormCaller       = 5
	AIRoleBombardier        = 6
	AIRoleRelentlessPursuer = 7
	AIRoleTerritorialBeast  = 8
	AIRoleBlindStalker      = 9
	// AIRoleWanderingBot (S492) -- real, found-live gap: this value was always real natively
	// (AI_ROLE_WANDERING_BOT) but was missing from both this const block AND validateCharacters'
	// own range check below, so a designer could never actually save a character with this role
	// at all -- the save would be rejected outright, not just hidden from the picker.
	AIRoleWanderingBot = 10
	// AIRoleMagistrate (11) -- SHANKPIT's civic boss (story_ai.h/story_ai.c's ai_combat_magistrate):
	// holds the bench instead of charging, carries the magnum and can hold the player in contempt
	// (a real stun) while the player is in sight. Added in the same pass as the native enum value:
	// a role the editor cannot save is a role that does not exist to a level author.
	AIRoleMagistrate = 11
)

// Real AIKit values (S492), hand-kept in sync with SHANKPIT's own AIKit enum
// (packages/simulation/story_ai.h) and apps/lobby/src/main.c's own kits[5] array order -- same
// established convention AIRole's own const block above uses.
const (
	AIKitAuto      = 0 // no author choice -- SHANKPIT's existing round-robin/witness_ai pick
	AIKitMannequin = 1
	AIKitStan      = 2
	AIKitMike      = 3
	AIKitLeela     = 4
	AIKitGeorge    = 5
)

// validateCharacters checks structural bounds and that every character's own role is a real,
// known AIRole value -- an unknown role is rejected at save time here rather than silently
// skipped later at spawn time (SHANKPIT's own server_apply_custom_level does its own defensive
// range check too, matching "an author's own stale/bad reference mustn't break the level," but
// catching it here gives the level author real, immediate feedback instead of a silent no-op
// enemy).
func validateCharacters(characters []Character) error {
	if len(characters) > MaxCharacters {
		return fmt.Errorf("shankpit: too many characters (%d, max %d -- SHANKPIT's own native STORY_AI_MAX can't hold more)", len(characters), MaxCharacters)
	}
	for i, c := range characters {
		if c.Role < AIRoleRiftHound || c.Role > AIRoleMagistrate {
			return fmt.Errorf("shankpit: character %d has unknown role %d", i, c.Role)
		}
		if c.Kit < AIKitAuto || c.Kit > AIKitGeorge {
			return fmt.Errorf("shankpit: character %d has unknown kit %d", i, c.Kit)
		}
	}
	return nil
}

// LevelExit is a real, author-placed trigger volume (S473, STORY_LEVEL_SEQUENCING_NORTHSTAR.md
// Phase 1 -- founder real-time: "we need the loading points or whatever the opposite of the
// spawners is") -- a player entering it server-side transitions to this LEVEL's own real
// NextLevelID (v0 is a chain, not a per-exit destination: every exit volume in a level leads to
// the same next level, see the NORTHSTAR doc for why a general graph is deliberately deferred).
// Same real "no cross-reference to resolve" simplicity Character already established -- Radius is
// the only field beyond a plain position.
type LevelExit struct {
	ID     int     `json:"id"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Z      float64 `json:"z"`
	Radius float64 `json:"radius"`
	// TargetSpawnerID (S491, founder real-time -- GTA-style building interiors: "how can i
	// specify which spawner the exit leads to for the seamless experience of exiting the
	// building"). 0 (default, every pre-S491 exit's own real absent-key JSON) means "no specific
	// target -- use the destination level's normal team/FFA spawner selection," completely
	// unchanged. >= 1 references a Spawner.ID in the level this LEVEL's own NextLevelID points
	// at -- deliberately NOT validated against that target level here (this level's own save/
	// validate pass has no reason to load a DIFFERENT level's data just to check this one
	// cross-reference, and SHANKPIT's native side already treats a stale/missing id as a real,
	// honest, non-fatal miss -- see custom_level_pick_spawner_by_id). NOCK's own editor UI is
	// where a designer picks this from the target level's real, live spawner list.
	TargetSpawnerID int `json:"target_spawner_id,omitempty"`
}

// MaxLevelExits mirrors SHANKPIT's own real LEVEL_BOXES_MAX_LEVEL_EXITS (packages/world/
// level_boxes.h) -- a real, sane v0 cap, matching MaxCharacters/MaxNavNodes's own reasoning (a
// level needs a handful of real exit points, not hundreds).
const MaxLevelExits = 8

// validateLevelExits checks structural bounds and that every exit's own radius is a real,
// positive number -- a zero/negative radius would never trigger (or would trigger everywhere,
// for a negative stored value squared downstream), caught here rather than silently authored.
func validateLevelExits(exits []LevelExit) error {
	if len(exits) > MaxLevelExits {
		return fmt.Errorf("shankpit: too many level exits (%d, max %d)", len(exits), MaxLevelExits)
	}
	for i, e := range exits {
		if e.Radius <= 0 {
			return fmt.Errorf("shankpit: level exit %d has non-positive radius %v", i, e.Radius)
		}
	}
	return nil
}

// MaxSpawners bounds how many spawn points one level may hold -- a real, sane v0 cap, mirroring
// MaxLevelObjects's own reasoning (a level needs a handful of spawns per team, not hundreds).
const MaxSpawners = 64

func validateSpawners(spawners []Spawner) error {
	if len(spawners) > MaxSpawners {
		return fmt.Errorf("shankpit: too many spawners (%d, max %d)", len(spawners), MaxSpawners)
	}
	for i, sp := range spawners {
		if sp.Team != SpawnerTeamFFA && sp.Team != SpawnerTeamRed && sp.Team != SpawnerTeamBlue {
			return fmt.Errorf("shankpit: spawner %d has invalid team %d (must be -1 FFA, 0 Red Team, or 1 Blue Team)", i, sp.Team)
		}
	}
	return nil
}

// MaxLevelObjects bounds how many object children one level may hold -- a real, sane v0 cap
// (mirrors MaxWalls's own reasoning), not unbounded.
const MaxLevelObjects = 50

// MaxLevelObjectDepth bounds recursive flatten nesting (levels containing objects that are
// levels containing objects...) -- founder: "its a bit fractal we can let it go further down or
// up." A real, finite safety bound, not infinite -- combined with the cycle check in
// flattenObjects, this is what keeps a level that (directly or indirectly) references itself from
// hanging or crashing Export.
const MaxLevelObjectDepth = 6

var validRotY = map[int]bool{0: true, 90: true, 180: true, 270: true}

func validateObjects(selfID int64, objs []LevelObject) error {
	if len(objs) > MaxLevelObjects {
		return fmt.Errorf("shankpit: too many objects (%d, max %d)", len(objs), MaxLevelObjects)
	}
	for i, o := range objs {
		if !validRotY[o.RotY] {
			return fmt.Errorf("shankpit: object %d has invalid rot_y %d (must be 0, 90, 180, or 270)", i, o.RotY)
		}
		hasLevel := o.RefLevelID != 0
		hasWidget := o.RefWidgetID != 0
		if hasLevel == hasWidget {
			return fmt.Errorf("shankpit: object %d must reference exactly one of ref_level_id or ref_widget_id", i)
		}
		if hasLevel && o.RefLevelID == selfID {
			return fmt.Errorf("shankpit: object %d references its own parent level directly -- not allowed (deeper cycles are caught at export time)", i)
		}
	}
	return nil
}

// GridCellSize is the real, fixed, constant world-unit size of one ground-plane grid square --
// founder, direct: "the squares are always the same size" / "so the units needs to be the number
// of squares in the grid." The plane's own real editable field is a SQUARE COUNT
// (GroundPlaneSquares), not a raw world-unit length -- the actual world-unit footprint is always
// GroundPlaneSquares * GridCellSize.
//
// REAL, FOUND, LIVE value, not invented: SHANKPIT's own native client (apps/lobby/src/main.c)
// already has a real, working "Matrix floor" grid + a magenta-glow footstep trail effect
// (draw_grid/update_and_draw_trails) at a fixed real cell size, `#define GRID_SIZE 50.0f` --
// founder, direct: "shankpit has it built in that the grid lights up when you touch it... it
// would be great if we integrated with that." This constant matches that exactly (not 1.0) so a
// level authored here lines up, square-for-square, with the real in-game glowing-trail floor
// instead of introducing a second, mismatched grid convention. Shared, by convention (not by
// import -- this is a Go/C/TS boundary with no shared schema to generate from), with the
// identical constant in ShankpitLevelEditor.tsx and packages/world/level_boxes.h -- kept in sync
// by hand.
const GridCellSize = 50.0

// Level is one row of the shankpit_levels table.
type Level struct {
	ID     int64   `json:"id"`
	Name   string  `json:"name"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
	Depth  float64 `json:"depth"`
	// GroundPlaneEnabled/GroundPlaneSquares (founder real-time: "i want there to be a plane by
	// default that the player collides with - the checkerboard in the level editor - that
	// should constitute the plane for that level... configurable in terms of size... turn on
	// able and off able per level") -- a real, first-class, per-level, persisted property, not a
	// Wall and not a hardcoded engine default. GroundPlaneSquares is a real square COUNT (see
	// GridCellSize's own doc comment for why), not a raw length.
	GroundPlaneEnabled bool `json:"ground_plane_enabled"`
	GroundPlaneSquares int  `json:"ground_plane_squares"`
	// Enclosed (S493, founder real-time: "theres not much difference between having lights on
	// and not having lights - its still basically illuminated in this totally enclosed level").
	// A real, per-level, designer-set lighting hint -- when true, the native client switches to
	// RETRO_LIGHTING_INTERIOR_FLAT (zero sun/moon sky-fill) instead of the outdoor default, so
	// real darkness and real per-fixture (HPS/IPS) point lights actually matter. Deliberately set
	// via a dedicated SetEnclosed method (mirroring SetDefaultQueueLevel/SetStoryStartLevel's own
	// shape), NOT threaded through CreateLevel/UpdateLevel's own already-large positional
	// signature -- see that migration's own doc comment for the full rationale.
	Enclosed bool `json:"enclosed"`
	// FloorTint (kanban #533) -- per-level ground-plane colour + alpha; nil = the engine's default floor.
	FloorTint *FloorTint `json:"floor_tint"`
	// BrickDamage -- persisted destructible-brick damage, see BrickCell.
	BrickDamage []BrickCell   `json:"brick_damage"`
	Walls       []Wall        `json:"walls"`
	Objects     []LevelObject `json:"objects"`
	// Spawners (S459-58) -- real, author-placed spawn points, team-tagged with FFA fallback. See
	// Spawner's own doc comment for the real team convention.
	Spawners []Spawner `json:"spawners"`
	// Doors -- real, author-attached scriptable doors. See Door's own doc comment.
	Doors []Door `json:"doors"`
	// NavNodes -- real, author-placed waypoint/cover nodes. See NavNode's own doc comment.
	NavNodes []NavNode `json:"nav_nodes"`
	// Characters -- real, author-placed story_ai NPCs. See Character's own doc comment.
	Characters []Character `json:"characters"`
	// LevelExits -- real, author-placed exit trigger volumes. See LevelExit's own doc comment.
	LevelExits []LevelExit `json:"level_exits"`
	// NextLevelID (S473, STORY_LEVEL_SEQUENCING_NORTHSTAR.md Phase 1) -- nullable: no value is a
	// real, honest "end of the story" or "not part of a chain" state, not an error. v0 is a real
	// CHAIN (one next level per level), not a general branching graph -- see the NORTHSTAR doc for
	// why. Validated as "must reference a real, existing level" at save time (validateNextLevelID,
	// a DB-backed check, not a pure structural one like the other validators in this file).
	NextLevelID *int64 `json:"next_level_id"`
	// IsStoryStart (S473) -- exactly one level may hold this at a time, same real
	// "exactly one, enforced in Go, no SQL partial-unique-index" shape IsDefaultQueue already
	// established below. MODE_STORY's own match init discovers this through the ordinary,
	// already-public level LIST endpoint, same discovery mechanism IsDefaultQueue already uses --
	// see SetStoryStartLevel's own doc comment for the real enforcement.
	IsStoryStart bool `json:"is_story_start"`
	// Collection -- "levels" (default) or "zombies": the ZOMBIES sandbox's own level repository.
	// IsZombieDefault -- exactly one zombies-collection level the sandbox loads (SetZombieDefaultLevel).
	Collection      string `json:"collection"`
	IsZombieDefault bool   `json:"is_zombie_default"`
	// IsDefaultQueue (S459-41, founder real-time: "need to add an option to shankpit levels to
	// set a level as default for queue") -- exactly one level may be the real, global QUEUE
	// default at a time, same real shape shankpit_sprays.IsDefault already established. The
	// native SHANKPIT game server/client both discover this through the ordinary, already-public
	// level LIST endpoint (no name-lookup, no new endpoint) -- see SetDefaultQueueLevel's own doc
	// comment for the real enforcement.
	IsDefaultQueue bool   `json:"is_default_queue"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

// ExportDoc is the real, native-loader-facing shape (SHANKPIT's own real physics.h `Box`/
// `phys_set_custom_level` contract -- see packages/world/level_boxes.h's own doc comment for the
// real, found-live correction on which native format this actually targets) -- narrower than
// Level (no id/timestamps), matching internal/brawlpit's own ExportDoc precedent exactly.
type ExportDoc struct {
	Version            int     `json:"version"`
	Name               string  `json:"name"`
	Width              float64 `json:"width"`
	Height             float64 `json:"height"`
	Depth              float64 `json:"depth"`
	GroundPlaneEnabled bool    `json:"ground_plane_enabled"`
	GroundPlaneSquares int     `json:"ground_plane_squares"`
	// Enclosed (S493) -- real, native-loader-facing (SHANKPIT/packages/world/level_boxes.h's own
	// CustomLevelData.enclosed) -- see Level.Enclosed's own doc comment for the full rationale.
	Enclosed bool `json:"enclosed,omitempty"`
	// FloorTint (kanban #533) -- native-loader-facing, see Level.FloorTint.
	FloorTint *FloorTint `json:"floor_tint,omitempty"`
	// BrickDamage -- see BrickCell. Wall indices refer to this doc's own flattened Walls order.
	BrickDamage []BrickCell `json:"brick_damage,omitempty"`
	Walls       []Wall      `json:"walls"`
	// Spawners (S459-58) -- real, author-placed spawn points, exported unchanged (no per-object
	// flattening/transform is applied, matching the real, honest, not-yet-built limit already
	// documented on flattenObjects: only the root level's own real fields reach the native
	// client). See Spawner's own doc comment for the real team convention.
	Spawners []Spawner `json:"spawners,omitempty"`
	// BuggySpawns (#464/#466) -- one per wall named buggy_spawn* (see buggySpawnYaw): a tile placed in
	// the level itself or inside a placed widget (widgets are flattened above, so both reach here). The
	// tile wall stays in Walls as a real, visible pad; this list tells the native loader where a buggy
	// spawns on it. y is the tile's top surface.
	BuggySpawns []BuggySpawnExport `json:"buggy_spawns,omitempty"`
	// HorseSpawns -- one per wall named horse_spawn* (see horseSpawnYaw): the farm / paddock pads. The
	// same name-convention-on-an-ordinary-wall trick as BuggySpawns, so a horse farm is authored in
	// NOCK (or Blender) and the native loader (SHANKPIT packages/world/level_boxes.h horse_spawns)
	// spawns a real HorseState actor on each pad. The tile wall stays in Walls as a visible pad.
	HorseSpawns []HorseSpawnExport `json:"horse_spawns,omitempty"`
	// VehicleSpawns -- every author-placed vehicle, one list (buggy, rocket, heli, recon, fly,
	// plane), because the roster outgrew the single-purpose buggy tile. A legacy buggy_spawn tile
	// is exported here as kind "buggy" as well, so both authoring routes reach the one native path
	// (SHANKPIT packages/world/level_boxes.h vehicle_spawns).
	VehicleSpawns []VehicleSpawnExport `json:"vehicle_spawns,omitempty"`
	// LabStations (SECTION 592, founder real-time: LAB affordances in the INTERIOR-cloned LAB level) -- one
	// per wall named lab_<kind> (see labStationKind), a tile in the level or in a placed widget. The wall stays
	// as the visible machine body; this list tells the native loader where the interactive station is.
	LabStations []LabStationExport `json:"lab_stations,omitempty"`
	// Doors -- the real, native-loader-facing shape SHANKPIT/packages/world/level_boxes.h's own
	// door parser expects exactly ({box_index, script_url}, script_path deliberately never set
	// here -- every door authored through NOCK goes via the real, downloadable script repository,
	// script_path stays a local-dev-only fallback on the native side). See doorsForExport.
	Doors []DoorExport `json:"doors,omitempty"`
	// NavNodes -- the real, native-loader-facing shape SHANKPIT/packages/world/level_boxes.h's
	// own nav-node parser expects exactly (x/y/z, is_cover, cover_dir_x/z, neighbors as 0-based
	// array POSITIONS -- not any node's own persisted id). See navNodesForExport.
	NavNodes []NavNodeExport `json:"nav_nodes,omitempty"`
	// Characters -- the real, native-loader-facing shape SHANKPIT's own new LevelCharacter parser
	// expects exactly (role/x/y/z). Only meaningful when the exported level loads in MODE_STORY/
	// MODE_STORY_CAVE on the dedicated server -- server_apply_custom_level's own real game-mode
	// gate decides whether these actually spawn, not this field's mere presence.
	Characters []CharacterExport `json:"characters,omitempty"`
	// LevelExits -- the real, native-loader-facing shape SHANKPIT's own new LevelExit parser
	// expects exactly (x/y/z/radius). See levelExitsForExport.
	LevelExits []LevelExitExport `json:"level_exits,omitempty"`
	// NextLevelID (S473) -- carried through unchanged from the source Level (no cross-reference to
	// resolve -- unlike Door/NavNode, a level id IS the real, final identifier the native loader
	// needs, not an author-facing id requiring position translation). Omitted entirely (not a
	// zeroed 0) when nil, so the native loader's own "0 = none" sentinel (see level_boxes.h's own
	// doc comment) is never confused with a real level id -- omitempty on a *int64 that's nil
	// serializes to nothing, matching this file's own "absent key is a real, honest empty state"
	// convention every other omitempty field here already uses.
	NextLevelID *int64 `json:"next_level_id,omitempty"`
	// Materials (S459-16) -- every real, currently-defined material's own shading parameters,
	// embedded directly so the native loader gets everything it needs from ONE fetch (no second
	// round-trip to a separate materials endpoint just to render a level). See
	// materialsForExport's own doc comment for exactly what "TextureURL" means here.
	Materials []MaterialExport `json:"materials,omitempty"`
	// Extra -- export fields the row does not model (shankpit_level_extras, level_extras.go), written out by
	// MarshalJSON only where the computed export left a gap.
	Extra map[string]json.RawMessage `json:"-"`
}

// MaterialExport is the real, native-loader-facing shape of a material -- narrower than Material
// (no id/timestamps), matching every other ExportDoc field's own "narrower than the DB row"
// convention. TextureURL is a real, absolute URL into NOCK's own texture image endpoint when the
// material has a texture_id set, but see this package's own doc comment: the native client does
// not fetch/decode it yet (no image codec) -- it is real, present data for the day that lands,
// not dead weight kept "just in case."
// DoorExport is the real, native-loader-facing shape of one door -- narrower than Door (no id),
// matching every other ExportDoc field's own "narrower than the DB row" convention. BoxIndex is
// this door's wall's own 0-based position in the exported walls[] array (see doorsForExport's own
// doc comment for exactly how that position is derived), NOT the door's own WallID or the wall's
// own persisted Wall.ID -- level_boxes.h's door parser indexes directly into the boxes it just
// parsed from walls[], in order.
type DoorExport struct {
	BoxIndex  int    `json:"box_index"`
	ScriptURL string `json:"script_url"`
}

// NavNodeExport is the real, native-loader-facing shape of one nav node -- narrower than NavNode
// (no id), matching every other ExportDoc field's own "narrower than the DB row" convention.
// Neighbors are 0-based POSITIONS in the exported nav_nodes[] array (see navNodesForExport's own
// doc comment), NOT any node's own persisted NeighborIDs -- level_boxes.h's nav-node parser
// indexes directly into the nodes it just parsed, in order, same real convention DoorExport's
// own BoxIndex already established for walls.
type NavNodeExport struct {
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	Z         float64 `json:"z"`
	IsCover   bool    `json:"is_cover"`
	CoverDirX float64 `json:"cover_dir_x"`
	CoverDirZ float64 `json:"cover_dir_z"`
	Neighbors []int   `json:"neighbors"`
}

// CharacterExport is the real, native-loader-facing shape of one character -- narrower than
// Character (no id), matching every other ExportDoc field's own "narrower than the DB row"
// convention. Unlike DoorExport/NavNodeExport, no position/id resolution happens here -- a
// character has no cross-reference to translate, it's exported as authored.
type CharacterExport struct {
	Role int     `json:"role"`
	Kit  int     `json:"kit"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	Z    float64 `json:"z"`
}

// LevelExitExport is the real, native-loader-facing shape of one exit trigger volume -- narrower
// than LevelExit (no id), matching CharacterExport's own "no cross-reference, plain field-for-
// field map" precedent exactly.
type LevelExitExport struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Z      float64 `json:"z"`
	Radius float64 `json:"radius"`
	// TargetSpawnerID (S491) -- unlike LevelExit's own ID field (an authoring-only identity,
	// dropped here same as every other export type in this file), this one IS needed by the
	// native client (level_boxes.h's own LevelExit.target_spawner_id) -- see LevelExit's own doc
	// comment for the full rationale.
	TargetSpawnerID int `json:"target_spawner_id,omitempty"`
}

type MaterialExport struct {
	Name       string  `json:"name"`
	ShaderName string  `json:"shader_name"`
	Specular   float64 `json:"specular"`
	Shininess  float64 `json:"shininess"`
	// Friction (S478b) -- the real, native-consumed ground-friction value for any box resolving
	// to this material. See Material.Friction's own doc comment for the full rationale.
	Friction float64 `json:"friction"`
	// Density (kg/m^3, 2026-10-16) -- the material's mass density for SHANKPIT's destructible-brick
	// rigid bodies (packages/simulation/brick_bodies.h). Omitted when 0 = unset: the native engine
	// then uses its own per-kind default.
	Density    float64 `json:"density,omitempty"`
	TextureURL string  `json:"texture_url,omitempty"`
}

var validLevelName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 _-]{0,63}$`)

// ValidateName rejects an empty or over-long/oddly-charactered level name -- same real bound
// internal/brawlpit.ValidateName already uses (a level name is a real, display-facing title, not
// a filesystem path component).
func ValidateName(name string) error {
	if !validLevelName.MatchString(name) {
		return fmt.Errorf("shankpit: invalid level name %q (must match %s)", name, validLevelName.String())
	}
	return nil
}

// MaxWalls mirrors SHANKPIT/packages/map/map.h's own real `Wall walls[...]` fixed-array capacity (raised 100 -> 2048, founder 2026-10-04, in sync with LEVEL_BOXES_MAX)
// -- kept in exact sync so a level saved here can never exceed what the native GameMap can
// actually hold, same real reason internal/brawlpit.MaxPlatforms exists.
const MaxWalls = 2048

// MinGroundPlaneSquares/MaxGroundPlaneSquares bound the real, editable square-count field --
// a real, sane range (1 = a single 1x1 square, 2000 = a 2000x2000-unit plane, comfortably larger
// than any real level authored here yet) rather than an unbounded integer.
const MinGroundPlaneSquares = 1
const MaxGroundPlaneSquares = 2000

func validateGroundPlane(squares int) error {
	if squares < MinGroundPlaneSquares || squares > MaxGroundPlaneSquares {
		return fmt.Errorf("shankpit: ground_plane_squares must be in [%d, %d], got %d", MinGroundPlaneSquares, MaxGroundPlaneSquares, squares)
	}
	return nil
}

// validateAssetID accepts "" (no skin) or a bare token of [A-Za-z0-9_.-], at most 40 bytes, not starting with a dot and containing no "..":
// mirrors SHANKPIT's level_boxes_parse_asset_id so the editor can never save an id the native loader would silently drop.
func validateAssetID(id string) error {
	if id == "" {
		return nil
	}
	if len(id) > 40 || id[0] == '.' || strings.Contains(id, "..") {
		return fmt.Errorf("bad asset id %q", id)
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.') {
			return fmt.Errorf("bad asset id %q (allowed: letters, digits, _ - .)", id)
		}
	}
	return nil
}

func validateWalls(walls []Wall) error {
	if len(walls) > MaxWalls {
		return fmt.Errorf("shankpit: too many walls (%d, max %d -- SHANKPIT's own native GameMap can't hold more)", len(walls), MaxWalls)
	}
	for i, w := range walls {
		if w.SX <= 0 || w.SY <= 0 || w.SZ <= 0 {
			return fmt.Errorf("shankpit: wall %d has non-positive size (%g x %g x %g)", i, w.SX, w.SY, w.SZ)
		}
		if err := validateAssetID(w.Mesh); err != nil {
			return fmt.Errorf("shankpit: wall %d mesh: %w", i, err)
		}
		if err := validateAssetID(w.NormalMap); err != nil {
			return fmt.Errorf("shankpit: wall %d normal_map: %w", i, err)
		}
		if w.LodBias < -3 || w.LodBias > 3 {
			return fmt.Errorf("shankpit: wall %d lod_bias %d out of range [-3, 3]", i, w.LodBias)
		}
		if w.NormalMap != "" && w.Mesh == "" {
			return fmt.Errorf("shankpit: wall %d has a normal_map but no mesh to wear it", i)
		}
		for _, c := range []struct {
			name string
			v    float64
		}{{"r", w.R}, {"g", w.G}, {"b", w.B}} {
			if c.v < 0 || c.v > 1 {
				return fmt.Errorf("shankpit: wall %d has out-of-range %s %g (must be in [0, 1], matching this codebase's own real OpenGL color convention)", i, c.name, c.v)
			}
		}
	}
	return nil
}

// LevelStore is the real SQLite-backed CRUD layer.
type LevelStore struct {
	DB *sql.DB
	// Materials resolves each exported wall's own Material name into real shading parameters
	// (S459-16) -- nil is a real, valid, "materials feature not wired up" state (e.g. an older
	// caller/test that doesn't need it): Export falls back to embedding no Materials array at all
	// rather than panicking, and the native client's own DefaultMaterialName fallback covers it.
	Materials *MaterialStore
	// Widgets resolves a LevelObject's own RefWidgetID (S482) at flatten time -- nil is a real,
	// valid state for a caller/test that never places a widget-referencing object; flattenObjects
	// returns a real, honest error for a widget-referencing object only if one is actually
	// encountered with this field unset, not eagerly.
	Widgets *WidgetStore
}

// CreateLevel inserts a new, real, independent level row. A level may start with zero walls (v0's
// own real "create a level, then add a cube" flow, S459-01 before S459-04) -- unlike BRAWLPIT's
// own CreateLevel, an empty wall list is not an error here, since there is no equivalent real
// native-loader requirement forcing "at least one platform" the way BRAWLPIT's 2D format does.
func (s *LevelStore) CreateLevel(ctx context.Context, name string, width, height, depth float64, groundPlaneEnabled bool, groundPlaneSquares int, walls []Wall, objects []LevelObject, spawners []Spawner, doors []Door, navNodes []NavNode, characters []Character, levelExits []LevelExit, nextLevelID *int64) (*Level, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	if err := validateGroundPlane(groundPlaneSquares); err != nil {
		return nil, err
	}
	if err := validateWalls(walls); err != nil {
		return nil, err
	}
	if err := validateObjects(0, objects); err != nil {
		return nil, err
	}
	if err := validateSpawners(spawners); err != nil {
		return nil, err
	}
	if err := validateDoors(doors, walls); err != nil {
		return nil, err
	}
	if err := validateNavNodes(navNodes); err != nil {
		return nil, err
	}
	if err := validateCharacters(characters); err != nil {
		return nil, err
	}
	if err := validateLevelExits(levelExits); err != nil {
		return nil, err
	}
	if err := s.validateNextLevelID(ctx, 0, nextLevelID); err != nil {
		return nil, err
	}
	if walls == nil {
		walls = []Wall{}
	}
	if objects == nil {
		objects = []LevelObject{}
	}
	if spawners == nil {
		spawners = []Spawner{}
	}
	if doors == nil {
		doors = []Door{}
	}
	if navNodes == nil {
		navNodes = []NavNode{}
	}
	if characters == nil {
		characters = []Character{}
	}
	if levelExits == nil {
		levelExits = []LevelExit{}
	}
	wallsJSON, err := json.Marshal(walls)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal walls: %w", err)
	}
	objectsJSON, err := json.Marshal(objects)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal objects: %w", err)
	}
	spawnersJSON, err := json.Marshal(spawners)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal spawners: %w", err)
	}
	doorsJSON, err := json.Marshal(doors)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal doors: %w", err)
	}
	navNodesJSON, err := json.Marshal(navNodes)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal nav nodes: %w", err)
	}
	charactersJSON, err := json.Marshal(characters)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal characters: %w", err)
	}
	levelExitsJSON, err := json.Marshal(levelExits)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal level exits: %w", err)
	}
	res, err := s.DB.ExecContext(ctx,
		`INSERT INTO shankpit_levels (name, width, height, depth, ground_plane_enabled, ground_plane_squares, walls_json, objects_json, spawners_json, doors_json, nav_nodes_json, characters_json, level_exits_json, next_level_id) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		name, width, height, depth, groundPlaneEnabled, groundPlaneSquares, string(wallsJSON), string(objectsJSON), string(spawnersJSON), string(doorsJSON), string(navNodesJSON), string(charactersJSON), string(levelExitsJSON), nextLevelID)
	if err != nil {
		return nil, fmt.Errorf("shankpit: create level: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("shankpit: create level: %w", err)
	}
	return s.GetLevel(ctx, id)
}

// validateNextLevelID checks that nextLevelID, if set, references a real, existing level -- a DB-
// backed check (unlike this file's other, purely structural validators) since "does this id
// exist" can only be answered against the store itself. selfID (0 for a not-yet-created level, via
// CreateLevel) rejects a level naming itself as its own next level -- a real, trivial one-node
// cycle, same class of guard validateObjects already applies to LevelObject.RefLevelID.
func (s *LevelStore) validateNextLevelID(ctx context.Context, selfID int64, nextLevelID *int64) error {
	if nextLevelID == nil {
		return nil
	}
	if *nextLevelID == selfID {
		return fmt.Errorf("shankpit: level cannot reference itself as its own next_level_id")
	}
	var exists int
	if err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM shankpit_levels WHERE id = ?`, *nextLevelID).Scan(&exists); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("shankpit: next_level_id %d does not reference a real level", *nextLevelID)
		}
		return fmt.Errorf("shankpit: validate next_level_id: %w", err)
	}
	return nil
}

// GetLevel returns the full row, including its real wall list.
func (s *LevelStore) GetLevel(ctx context.Context, id int64) (*Level, error) {
	row := s.DB.QueryRowContext(ctx,
		`SELECT id, name, width, height, depth, ground_plane_enabled, ground_plane_squares, enclosed, floor_tint_json, brick_damage_json, walls_json, objects_json, spawners_json, doors_json, nav_nodes_json, characters_json, level_exits_json, next_level_id, is_story_start, is_default_queue, collection, is_zombie_default, created_at, updated_at
		 FROM shankpit_levels WHERE id = ?`, id)
	l, err := scanLevel(row)
	if err != nil {
		return nil, err
	}
	s.applyStyles(ctx, l)
	return l, nil
}

func scanLevel(row *sql.Row) (*Level, error) {
	var l Level
	var wallsJSON, objectsJSON, spawnersJSON, doorsJSON, navNodesJSON, charactersJSON, levelExitsJSON, brickDamageJSON, floorTintJSON string
	var nextLevelID sql.NullInt64
	if err := row.Scan(&l.ID, &l.Name, &l.Width, &l.Height, &l.Depth, &l.GroundPlaneEnabled, &l.GroundPlaneSquares, &l.Enclosed, &floorTintJSON, &brickDamageJSON, &wallsJSON, &objectsJSON, &spawnersJSON, &doorsJSON, &navNodesJSON, &charactersJSON, &levelExitsJSON, &nextLevelID, &l.IsStoryStart, &l.IsDefaultQueue, &l.Collection, &l.IsZombieDefault, &l.CreatedAt, &l.UpdatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("shankpit: level not found")
		}
		return nil, fmt.Errorf("shankpit: get level: %w", err)
	}
	l.FloorTint = unmarshalFloorTint(floorTintJSON)
	if nextLevelID.Valid {
		l.NextLevelID = &nextLevelID.Int64
	}
	if err := json.Unmarshal([]byte(brickDamageJSON), &l.BrickDamage); err != nil {
		return nil, fmt.Errorf("shankpit: decode stored brick damage: %w", err)
	}
	if err := json.Unmarshal([]byte(wallsJSON), &l.Walls); err != nil {
		return nil, fmt.Errorf("shankpit: decode stored walls: %w", err)
	}
	if err := json.Unmarshal([]byte(objectsJSON), &l.Objects); err != nil {
		return nil, fmt.Errorf("shankpit: decode stored objects: %w", err)
	}
	if err := json.Unmarshal([]byte(spawnersJSON), &l.Spawners); err != nil {
		return nil, fmt.Errorf("shankpit: decode stored spawners: %w", err)
	}
	if err := json.Unmarshal([]byte(navNodesJSON), &l.NavNodes); err != nil {
		return nil, fmt.Errorf("shankpit: decode stored nav nodes: %w", err)
	}
	if err := json.Unmarshal([]byte(charactersJSON), &l.Characters); err != nil {
		return nil, fmt.Errorf("shankpit: decode stored characters: %w", err)
	}
	if err := json.Unmarshal([]byte(doorsJSON), &l.Doors); err != nil {
		return nil, fmt.Errorf("shankpit: decode stored doors: %w", err)
	}
	if err := json.Unmarshal([]byte(levelExitsJSON), &l.LevelExits); err != nil {
		return nil, fmt.Errorf("shankpit: decode stored level exits: %w", err)
	}
	return &l, nil
}

// LevelSummary is the real, lightweight shape a level LIST returns -- everything about a Level
// except its own full wall array, matching internal/brawlpit.LevelSummary's own precedent.
type LevelSummary struct {
	ID                 int64   `json:"id"`
	Name               string  `json:"name"`
	Width              float64 `json:"width"`
	Height             float64 `json:"height"`
	Depth              float64 `json:"depth"`
	GroundPlaneEnabled bool    `json:"ground_plane_enabled"`
	GroundPlaneSquares int     `json:"ground_plane_squares"`
	WallCount          int     `json:"wall_count"`
	ObjectCount        int     `json:"object_count"`
	SpawnerCount       int     `json:"spawner_count"`
	DoorCount          int     `json:"door_count"`
	NavNodeCount       int     `json:"nav_node_count"`
	CharacterCount     int     `json:"character_count"`
	LevelExitCount     int     `json:"level_exit_count"`
	// IsStoryStart (S473) -- same real discovery-via-LIST shape IsDefaultQueue already
	// established. See Level's own doc comment for the full enforcement story.
	IsStoryStart    bool   `json:"is_story_start"`
	IsDefaultQueue  bool   `json:"is_default_queue"`
	Collection      string `json:"collection"`
	IsZombieDefault bool   `json:"is_zombie_default"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

// ListLevels returns every level as a real, lightweight summary, newest first -- the real
// level-select registry primitive this section exists to build.
func (s *LevelStore) ListLevels(ctx context.Context) ([]LevelSummary, error) {
	return s.ListLevelsIn(ctx, CollectionLevels)
}

// Level repositories ("collections") sharing the shankpit_levels table.
const (
	CollectionLevels  = "levels"
	CollectionZombies = "zombies"
)

// ListLevelsIn lists one collection ("levels" or "zombies"), newest first.
func (s *LevelStore) ListLevelsIn(ctx context.Context, collection string) ([]LevelSummary, error) {
	if collection != CollectionZombies {
		collection = CollectionLevels
	}
	rows, err := s.DB.QueryContext(ctx,
		`SELECT id, name, width, height, depth, ground_plane_enabled, ground_plane_squares, walls_json, objects_json, spawners_json, doors_json, nav_nodes_json, characters_json, level_exits_json, is_story_start, is_default_queue, collection, is_zombie_default, created_at, updated_at
		 FROM shankpit_levels WHERE collection = ? ORDER BY created_at DESC, id DESC`, collection)
	if err != nil {
		return nil, fmt.Errorf("shankpit: list levels: %w", err)
	}
	defer rows.Close()

	out := []LevelSummary{}
	for rows.Next() {
		var sum LevelSummary
		var wallsJSON, objectsJSON, spawnersJSON, doorsJSON, navNodesJSON, charactersJSON, levelExitsJSON string
		if err := rows.Scan(&sum.ID, &sum.Name, &sum.Width, &sum.Height, &sum.Depth, &sum.GroundPlaneEnabled, &sum.GroundPlaneSquares, &wallsJSON, &objectsJSON, &spawnersJSON, &doorsJSON, &navNodesJSON, &charactersJSON, &levelExitsJSON, &sum.IsStoryStart, &sum.IsDefaultQueue, &sum.Collection, &sum.IsZombieDefault, &sum.CreatedAt, &sum.UpdatedAt); err != nil {
			return nil, fmt.Errorf("shankpit: list levels: %w", err)
		}
		var walls []Wall
		if err := json.Unmarshal([]byte(wallsJSON), &walls); err != nil {
			return nil, fmt.Errorf("shankpit: decode stored walls: %w", err)
		}
		var objects []LevelObject
		if err := json.Unmarshal([]byte(objectsJSON), &objects); err != nil {
			return nil, fmt.Errorf("shankpit: decode stored objects: %w", err)
		}
		var spawners []Spawner
		if err := json.Unmarshal([]byte(spawnersJSON), &spawners); err != nil {
			return nil, fmt.Errorf("shankpit: decode stored spawners: %w", err)
		}
		var doors []Door
		if err := json.Unmarshal([]byte(doorsJSON), &doors); err != nil {
			return nil, fmt.Errorf("shankpit: decode stored doors: %w", err)
		}
		var navNodes []NavNode
		if err := json.Unmarshal([]byte(navNodesJSON), &navNodes); err != nil {
			return nil, fmt.Errorf("shankpit: decode stored nav nodes: %w", err)
		}
		var characters []Character
		if err := json.Unmarshal([]byte(charactersJSON), &characters); err != nil {
			return nil, fmt.Errorf("shankpit: decode stored characters: %w", err)
		}
		var levelExits []LevelExit
		if err := json.Unmarshal([]byte(levelExitsJSON), &levelExits); err != nil {
			return nil, fmt.Errorf("shankpit: decode stored level exits: %w", err)
		}
		sum.WallCount = len(walls)
		sum.ObjectCount = len(objects)
		sum.SpawnerCount = len(spawners)
		sum.DoorCount = len(doors)
		sum.NavNodeCount = len(navNodes)
		sum.CharacterCount = len(characters)
		sum.LevelExitCount = len(levelExits)
		out = append(out, sum)
	}
	return out, rows.Err()
}

// UpdateLevel replaces a level's own real editable fields in place -- the web editor's own real
// "save" action (dimensions + ground plane + the full wall layout can all change together in one
// save). This is the one endpoint both S459-04 "create a cube" (append a default wall to the
// array, save) and S459-05 "face-drag editing" (adjust an existing wall's center/size, save) both
// go through -- matching BRAWLPIT's own LevelStore precedent exactly: there is no separate "add
// one platform" endpoint there either, the whole array is replaced together.
func (s *LevelStore) UpdateLevel(ctx context.Context, id int64, width, height, depth float64, groundPlaneEnabled bool, groundPlaneSquares int, walls []Wall, objects []LevelObject, spawners []Spawner, doors []Door, navNodes []NavNode, characters []Character, levelExits []LevelExit, nextLevelID *int64) (*Level, error) {
	if err := validateGroundPlane(groundPlaneSquares); err != nil {
		return nil, err
	}
	if err := validateWalls(walls); err != nil {
		return nil, err
	}
	if err := validateObjects(id, objects); err != nil {
		return nil, err
	}
	if err := validateSpawners(spawners); err != nil {
		return nil, err
	}
	if err := validateDoors(doors, walls); err != nil {
		return nil, err
	}
	if err := validateNavNodes(navNodes); err != nil {
		return nil, err
	}
	if err := validateCharacters(characters); err != nil {
		return nil, err
	}
	if err := validateLevelExits(levelExits); err != nil {
		return nil, err
	}
	if err := s.validateNextLevelID(ctx, id, nextLevelID); err != nil {
		return nil, err
	}
	if walls == nil {
		walls = []Wall{}
	}
	if objects == nil {
		objects = []LevelObject{}
	}
	if spawners == nil {
		spawners = []Spawner{}
	}
	if doors == nil {
		doors = []Door{}
	}
	if navNodes == nil {
		navNodes = []NavNode{}
	}
	if characters == nil {
		characters = []Character{}
	}
	if levelExits == nil {
		levelExits = []LevelExit{}
	}
	wallsJSON, err := json.Marshal(walls)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal walls: %w", err)
	}
	objectsJSON, err := json.Marshal(objects)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal objects: %w", err)
	}
	spawnersJSON, err := json.Marshal(spawners)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal spawners: %w", err)
	}
	doorsJSON, err := json.Marshal(doors)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal doors: %w", err)
	}
	navNodesJSON, err := json.Marshal(navNodes)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal nav nodes: %w", err)
	}
	charactersJSON, err := json.Marshal(characters)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal characters: %w", err)
	}
	levelExitsJSON, err := json.Marshal(levelExits)
	if err != nil {
		return nil, fmt.Errorf("shankpit: marshal level exits: %w", err)
	}
	res, err := s.DB.ExecContext(ctx,
		`UPDATE shankpit_levels SET width = ?, height = ?, depth = ?, ground_plane_enabled = ?, ground_plane_squares = ?, walls_json = ?, objects_json = ?, spawners_json = ?, doors_json = ?, nav_nodes_json = ?, characters_json = ?, level_exits_json = ?, next_level_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`,
		width, height, depth, groundPlaneEnabled, groundPlaneSquares, string(wallsJSON), string(objectsJSON), string(spawnersJSON), string(doorsJSON), string(navNodesJSON), string(charactersJSON), string(levelExitsJSON), nextLevelID, id)
	if err != nil {
		return nil, fmt.Errorf("shankpit: update level: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("shankpit: level %d not found", id)
	}
	return s.GetLevel(ctx, id)
}

// RenameLevel updates a level's own name in place.
func (s *LevelStore) RenameLevel(ctx context.Context, id int64, newName string) (*Level, error) {
	if err := ValidateName(newName); err != nil {
		return nil, err
	}
	res, err := s.DB.ExecContext(ctx,
		`UPDATE shankpit_levels SET name = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, newName, id)
	if err != nil {
		return nil, fmt.Errorf("shankpit: rename level: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("shankpit: level %d not found", id)
	}
	return s.GetLevel(ctx, id)
}

// SetDefaultQueueLevel marks id as the one real, global QUEUE default level, clearing every other
// row's own flag inside one transaction -- founder: "need to add an option to shankpit levels to
// set a level as default for queue." Same real "exactly one default, enforced in Go, no SQL
// partial-unique-index" pattern SetDefaultSpray already established.
func (s *LevelStore) SetDefaultQueueLevel(ctx context.Context, id int64) (*Level, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("shankpit: set default queue level: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE shankpit_levels SET is_default_queue = 0`); err != nil {
		return nil, fmt.Errorf("shankpit: set default queue level: %w", err)
	}
	res, err := tx.ExecContext(ctx, `UPDATE shankpit_levels SET is_default_queue = 1, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("shankpit: set default queue level: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("shankpit: level %d not found", id)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("shankpit: set default queue level: %w", err)
	}
	return s.GetLevel(ctx, id)
}

// SetZombieDefaultLevel makes id the one level the ZOMBIES sandbox loads (founder real-time,
// 2026-10-02: "a new button for set for zombies"). A level from the main registry is COPIED into the
// zombies repository first (the original stays untouched); a level already in the zombies
// collection is just flagged. Exactly one zombies-collection row holds the flag, enforced in Go.
func (s *LevelStore) SetZombieDefaultLevel(ctx context.Context, id int64) (*Level, error) {
	src, err := s.GetLevel(ctx, id)
	if err != nil {
		return nil, err
	}
	target := id
	if src.Collection != CollectionZombies {
		name := src.Name
		if len(name) > 40 {
			name = name[:40]
		}
		// Names are unique: a second "Set for ZOMBIES" on the same level (or one whose copy already
		// exists) used to fail on the name. Take the next free suffix instead.
		var cp *Level
		for n := 1; n <= 50; n++ {
			cand := name + "_ZOMBIES"
			if n > 1 {
				cand = fmt.Sprintf("%s_ZOMBIES_%d", name, n)
			}
			cp, err = s.CloneLevel(ctx, id, cand)
			if err == nil || !strings.Contains(err.Error(), "UNIQUE") {
				break
			}
		}
		if err != nil {
			return nil, err
		}
		target = cp.ID
		if _, err := s.DB.ExecContext(ctx, `UPDATE shankpit_levels SET collection = ?, brick_damage_json = ?, enclosed = ?, floor_tint_json = ? WHERE id = ?`,
			CollectionZombies, mustMarshalDamage(src.BrickDamage), src.Enclosed, marshalFloorTint(src.FloorTint), target); err != nil {
			return nil, fmt.Errorf("shankpit: set zombie default: %w", err)
		}
	}
	if err := s.markZombieDefault(ctx, target); err != nil {
		return nil, err
	}
	return s.GetLevel(ctx, target)
}

func (s *LevelStore) markZombieDefault(ctx context.Context, id int64) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("shankpit: set zombie default: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE shankpit_levels SET is_zombie_default = 0 WHERE collection = ?`, CollectionZombies); err != nil {
		return fmt.Errorf("shankpit: set zombie default: %w", err)
	}
	res, err := tx.ExecContext(ctx, `UPDATE shankpit_levels SET is_zombie_default = 1, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND collection = ?`, id, CollectionZombies)
	if err != nil {
		return fmt.Errorf("shankpit: set zombie default: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("shankpit: level %d not found in zombies collection", id)
	}
	return tx.Commit()
}

// SetStoryStartLevel marks id as the one real, global MODE_STORY entry level, clearing every
// other row's own flag inside one transaction -- same exact "exactly one, enforced in Go" shape
// SetDefaultQueueLevel already established above (S473, STORY_LEVEL_SEQUENCING_NORTHSTAR.md).
func (s *LevelStore) SetStoryStartLevel(ctx context.Context, id int64) (*Level, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("shankpit: set story start level: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE shankpit_levels SET is_story_start = 0`); err != nil {
		return nil, fmt.Errorf("shankpit: set story start level: %w", err)
	}
	res, err := tx.ExecContext(ctx, `UPDATE shankpit_levels SET is_story_start = 1, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("shankpit: set story start level: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("shankpit: level %d not found", id)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("shankpit: set story start level: %w", err)
	}
	return s.GetLevel(ctx, id)
}

// SetEnclosed (S493) toggles a level's own real "enclosed / indoor" lighting hint. Unlike
// SetDefaultQueueLevel/SetStoryStartLevel above, this is NOT an exclusive, "only one level at a
// time" flag -- any number of levels can each independently be enclosed or not -- so this is a
// plain, direct UPDATE, no transaction/clear-every-other-row step needed. See Level.Enclosed's
// own doc comment for the full rationale.
func (s *LevelStore) SetEnclosed(ctx context.Context, id int64, enclosed bool) (*Level, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE shankpit_levels SET enclosed = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, enclosed, id)
	if err != nil {
		return nil, fmt.Errorf("shankpit: set enclosed: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("shankpit: level %d not found", id)
	}
	return s.GetLevel(ctx, id)
}

// CloneLevel makes a real, full, independent copy of an existing level under a new name -- same
// real shape as internal/brawlpit.LevelStore's own CloneLevel. Deliberately does NOT copy
// IsStoryStart/IsDefaultQueue (a clone is never automatically the new default/story-start, same
// real "exactly one, explicit action required" reasoning both those flags' own setters already
// enforce) -- NextLevelID and LevelExits DO copy, matching every other real editable field here.
func (s *LevelStore) CloneLevel(ctx context.Context, id int64, newName string) (*Level, error) {
	src, err := s.GetLevel(ctx, id)
	if err != nil {
		return nil, err
	}
	lvl, err := s.CreateLevel(ctx, newName, src.Width, src.Height, src.Depth, src.GroundPlaneEnabled, src.GroundPlaneSquares, src.Walls, src.Objects, src.Spawners, src.Doors, src.NavNodes, src.Characters, src.LevelExits, src.NextLevelID)
	if err != nil {
		return nil, err
	}
	// the clone keeps the fields the row does not model (level_extras.go), not who saved the original
	extra, _, err := s.LevelExtras(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(extra) > 0 {
		if err := s.SetLevelExtras(ctx, lvl.ID, extra, ""); err != nil {
			return nil, err
		}
	}
	return lvl, nil
}

// DeleteLevel permanently removes a level row.
func (s *LevelStore) DeleteLevel(ctx context.Context, id int64) error {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM shankpit_levels WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("shankpit: delete level: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("shankpit: level %d not found", id)
	}
	return s.SetLevelExtras(ctx, id, nil, "")
}

// rotateY90 rotates a wall's own (x,z) center and (sx,sz) extents by a 0/90/180/270-degree
// Y-axis turn (founder: "snap rotate 90 degree turns is good for now") -- exact for an
// axis-aligned box at these angles (no trig needed): a 90/270 turn swaps X and Z (negating one),
// and swaps the sx/sz extents along with them since an axis-aligned box's own footprint rotates
// with it. y and sy are never touched -- this is Y-axis-only rotation, matching NOCK's own
// established "constrain Y" convention for objects elsewhere in this system.
func rotateY90(x, z, sx, sz float64, rotY int) (rx, rz, rsx, rsz float64) {
	switch rotY {
	case 90:
		return -z, x, sz, sx
	case 180:
		return -x, -z, sx, sz
	case 270:
		return z, -x, sz, sx
	default:
		return x, z, sx, sz
	}
}

// flattenObjects recursively resolves a level's own object children (each one a reference to
// another level, founder: "a map is a composition of levels ... its a bit fractal we can let it
// go further down or up") into a flat wall list the native SHANKPIT client already understands
// unchanged -- see this function's own call site in Export for why that matters. Each object's
// own transform (position + 90-degree Y rotation) is applied to every wall the referenced level
// contributes, INCLUDING that level's own further-nested objects (recursion), so an object that
// is itself a composed map works exactly the same as one that's a single flat level -- the real
// "smart document in photoshop where you have like a photoshop doc in a photoshop doc" self-
// similarity the founder asked for directly.
//
// visited is a real cycle guard (a level that directly or indirectly references itself would
// otherwise recurse forever) and depth is a real, finite backstop on top of it -- both return a
// real, honest error rather than hanging or silently truncating.
//
// REAL, HONEST, NOT-YET-BUILT: a referenced level's own ground plane (GroundPlaneEnabled/
// GroundPlaneSquares) is never composed here, regardless of the object's own PlaneVisible/
// PlaneSolid fields -- those are stored (see LevelObject's own doc comment) but not yet acted on.
// physics.h's own SCENE_CUSTOM_LEVEL only supports ONE ground plane for the whole scene today
// (a single enabled/squares pair, not one per placed object at its own offset); composing several
// independently-positioned, independently-toggleable planes is real, scoped future work, not
// something this pass silently fakes. Only the ROOT level's own plane (set on the top-level
// Export call) ever reaches the native client -- every nested object contributes geometry only,
// matching "DEFAULTS TO OFF" for the nested case.
//
// composedDoorRef -- S479 follow-up, founder real-time: "we need an actual object builder
// building a door as a level doesnt make any sense i need an actual door that is a door... we can
// clone doors and edit the geometry etc just like objects but its too weird" (root cause found
// directly in code: a door could previously ONLY attach to one of a level's own ROOT walls, never
// one contributed by a nested composed object -- so the founder's own natural instinct to author
// a reusable "door room" and place it as an Object anywhere, the exact same way every other
// reusable structure already works, silently could never carry a working door). NOT a real Door
// row/ID -- a door's own real ID is meaningless mid-flatten since flattenObjects doesn't know
// where in the FINAL combined walls[] its wall will land until Export's own top-level call
// finishes appending every object's contribution. wallIndex is relative to the []Wall this same
// flattenObjects call returns; Export translates it into a real final BoxIndex once it knows this
// call's own walls' starting offset within the combined list.
type composedDoorRef struct {
	wallIndex int
	scriptID  int64
}

func (s *LevelStore) flattenObjects(ctx context.Context, objects []LevelObject, originX, originY, originZ float64, originRotY int, visited map[int64]bool, depth int) ([]Wall, []composedDoorRef, error) {
	if depth > MaxLevelObjectDepth {
		return nil, nil, fmt.Errorf("shankpit: object nesting too deep (max %d) -- possible runaway composition", MaxLevelObjectDepth)
	}
	var outWalls []Wall
	var outDoors []composedDoorRef
	for _, obj := range objects {
		// S482, founder real-time: "i dont want to make doors be levels please - make widget or
		// something." A widget-referencing object composes its walls/doors the exact same real
		// way a level-referencing one does (reusing the identical transform math below), but
		// never recurses -- a Widget has no Objects of its own (real, deliberate v0 scope limit:
		// a leaf-level reusable geometry piece, not a recursively-composable one like a level),
		// and has no ground plane/dimension to (not) compose either, unlike a level object.
		if obj.RefWidgetID != 0 {
			if s.Widgets == nil {
				return nil, nil, fmt.Errorf("shankpit: object references widget %d but no WidgetStore is wired up", obj.RefWidgetID)
			}
			widget, err := s.Widgets.GetWidget(ctx, obj.RefWidgetID)
			if err != nil {
				return nil, nil, fmt.Errorf("shankpit: object references widget %d: %w", obj.RefWidgetID, err)
			}
			ox, oz, _, _ := rotateY90(obj.X, obj.Z, 0, 0, originRotY)
			worldX := originX + ox
			worldZ := originZ + oz
			worldY := originY + obj.Y
			worldRotY := (originRotY + obj.RotY) % 360

			childWallStart := len(outWalls)
			childWallIndexByID := make(map[int]int, len(widget.Walls))
			for i, w := range widget.Walls {
				childWallIndexByID[w.ID] = i
				rx, rz, rsx, rsz := rotateY90(w.X, w.Z, w.SX, w.SZ, worldRotY)
				outWalls = append(outWalls, Wall{
					ID: 0, X: worldX + rx, Y: worldY + w.Y, Z: worldZ + rz,
					SX: rsx, SY: w.SY, SZ: rsz,
					R: w.R, G: w.G, B: w.B, Friction: w.Friction, Material: w.Material,
					Name: rotatedSpawnName(w.Name, worldRotY),
				})
				carryOrientation(w, &outWalls[len(outWalls)-1], worldRotY)
			}
			for _, d := range widget.Doors {
				idx, ok := childWallIndexByID[d.WallID]
				if !ok {
					continue
				}
				outDoors = append(outDoors, composedDoorRef{wallIndex: childWallStart + idx, scriptID: d.ScriptID})
			}
			continue
		}
		if visited[obj.RefLevelID] {
			return nil, nil, fmt.Errorf("shankpit: level object cycle detected involving level %d", obj.RefLevelID)
		}
		child, err := s.GetLevel(ctx, obj.RefLevelID)
		if err != nil {
			return nil, nil, fmt.Errorf("shankpit: object references level %d: %w", obj.RefLevelID, err)
		}
		childVisited := make(map[int64]bool, len(visited)+1)
		for k := range visited {
			childVisited[k] = true
		}
		childVisited[obj.RefLevelID] = true

		// Compose the object's own local transform (its position/rotation within ITS parent)
		// with the parent's own already-accumulated world transform, so nesting several levels
		// deep places everything correctly, not just one level down.
		ox, oz, _, _ := rotateY90(obj.X, obj.Z, 0, 0, originRotY)
		worldX := originX + ox
		worldZ := originZ + oz
		worldY := originY + obj.Y
		worldRotY := (originRotY + obj.RotY) % 360

		childWallStart := len(outWalls)
		childWallIndexByID := make(map[int]int, len(child.Walls))
		for i, w := range child.Walls {
			childWallIndexByID[w.ID] = i
			rx, rz, rsx, rsz := rotateY90(w.X, w.Z, w.SX, w.SZ, worldRotY)
			outWalls = append(outWalls, Wall{
				ID: 0, X: worldX + rx, Y: worldY + w.Y, Z: worldZ + rz,
				SX: rsx, SY: w.SY, SZ: rsz,
				R: w.R, G: w.G, B: w.B, Friction: w.Friction,
				// Material -- S479, real, found-live bug (founder real-time: "the embeded levels
				// dont respect materials at least visually"): this struct literal never carried
				// the child wall's own Material field through, so every wall contributed by a
				// composed object silently fell back to DefaultMaterialName ("brick") regardless
				// of what it was actually authored with in its source level. Real, same fix shape
				// as R/G/B/Friction right above -- just a field that got missed when this literal
				// was first written (S459-15), not a design choice.
				Material: w.Material,
				Name:     rotatedSpawnName(w.Name, worldRotY),
			})
			carryOrientation(w, &outWalls[len(outWalls)-1], worldRotY)
		}
		// Carry the child's own real, directly-authored doors through -- a wall referencing a
		// since-deleted door target is a real, honest skip (same discipline doorsForExport
		// already applies to root doors), not an error.
		for _, d := range child.Doors {
			idx, ok := childWallIndexByID[d.WallID]
			if !ok {
				continue
			}
			outDoors = append(outDoors, composedDoorRef{wallIndex: childWallStart + idx, scriptID: d.ScriptID})
		}

		nestedWalls, nestedDoors, err := s.flattenObjects(ctx, child.Objects, worldX, worldY, worldZ, worldRotY, childVisited, depth+1)
		if err != nil {
			return nil, nil, err
		}
		nestedWallStart := len(outWalls)
		outWalls = append(outWalls, nestedWalls...)
		for _, nd := range nestedDoors {
			outDoors = append(outDoors, composedDoorRef{wallIndex: nestedWallStart + nd.wallIndex, scriptID: nd.scriptID})
		}
	}
	return outWalls, outDoors, nil
}

// Export returns the real, native-loader-facing document for a level -- the real end-to-end
// target the native SHANKPIT client actually consumes (apps/lobby + apps/server's own
// packages/world/level_boxes.h loader, S459-07/08/11). A level's own object children (S459-15)
// are recursively flattened into ONE flat wall list right here, server-side, in Go -- the native
// client itself needs zero changes to load a composed "map": it always just sees one flat
// walls[] + one ground-plane pair, the exact same shape as a single, object-free level, matching
// the founder's own explicit "we want them to load the totally same way."
func (s *LevelStore) Export(ctx context.Context, id int64) (*ExportDoc, error) {
	lvl, err := s.GetLevel(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.ExportLevel(ctx, lvl)
}

// ExportLevel builds the native-loader export for an in-memory level -- the saved row (Export) or an
// unsaved NOCK editor draft (live edit sessions: a player joining a session must see what the editor
// sees, not what was last saved). lvl.ID is only used as the cycle-guard seed.
func (s *LevelStore) ExportLevel(ctx context.Context, lvl *Level) (*ExportDoc, error) {
	id := lvl.ID
	walls := append([]Wall{}, lvl.Walls...)
	var composedDoors []composedDoorRef
	if len(lvl.Objects) > 0 {
		flattenedWalls, flattenedDoors, err := s.flattenObjects(ctx, lvl.Objects, 0, 0, 0, 0, map[int64]bool{id: true}, 1)
		if err != nil {
			return nil, err
		}
		rootWallCount := len(walls)
		walls = append(walls, flattenedWalls...)
		for _, d := range flattenedDoors {
			composedDoors = append(composedDoors, composedDoorRef{wallIndex: rootWallCount + d.wallIndex, scriptID: d.scriptID})
		}
	}
	if len(walls) > MaxWalls {
		return nil, fmt.Errorf("shankpit: composed level %d has too many boxes after flattening objects (%d, max %d)", id, len(walls), MaxWalls)
	}
	for i := range walls {
		walls[i].ID = i + 1 // renumbered sequentially -- see flattenObjects' own doc comment on why wall IDs are safe to reassign
	}
	materials, err := s.materialsForExport(ctx)
	if err != nil {
		return nil, err
	}
	buggySpawns := buggySpawnsForExport(walls)
	if len(buggySpawns) > MaxBuggySpawns {
		return nil, fmt.Errorf("shankpit: composed level %d has %d buggy_spawn tiles (max %d)", id, len(buggySpawns), MaxBuggySpawns)
	}
	horseSpawns := horseSpawnsForExport(walls)
	if len(horseSpawns) > MaxHorseSpawns {
		return nil, fmt.Errorf("shankpit: composed level %d has %d horse_spawn tiles (max %d)", id, len(horseSpawns), MaxHorseSpawns)
	}
	vehicleSpawns := vehicleSpawnsForExport(walls)
	if len(vehicleSpawns) > MaxVehicleSpawns {
		return nil, fmt.Errorf("shankpit: composed level %d has %d vehicle spawn tiles (max %d)", id, len(vehicleSpawns), MaxVehicleSpawns)
	}
	// S479 follow-up: a composed object's own doors (composedDoors, already-resolved final box
	// indices into the combined `walls` above) alongside this level's own root doors -- see
	// composedDoorRef's own doc comment for why doors previously could never survive being
	// placed as a reusable object.
	doorExports := doorsForExport(lvl.Doors, lvl.Walls)
	for _, d := range composedDoors {
		doorExports = append(doorExports, doorExportFor(d.wallIndex, d.scriptID))
	}
	if len(doorExports) > MaxDoors {
		return nil, fmt.Errorf("shankpit: composed level %d has too many doors after flattening objects (%d, max %d)", id, len(doorExports), MaxDoors)
	}
	var extra map[string]json.RawMessage
	if id > 0 {
		if extra, _, err = s.LevelExtras(ctx, id); err != nil {
			return nil, err
		}
	}
	return &ExportDoc{
		Extra:   extra,
		Version: 1, Name: lvl.Name, Width: lvl.Width, Height: lvl.Height, Depth: lvl.Depth,
		GroundPlaneEnabled: lvl.GroundPlaneEnabled, GroundPlaneSquares: lvl.GroundPlaneSquares, Enclosed: lvl.Enclosed, FloorTint: lvl.FloorTint,
		BrickDamage: lvl.BrickDamage, Walls: walls, Spawners: lvl.Spawners, BuggySpawns: buggySpawns, HorseSpawns: horseSpawns, VehicleSpawns: vehicleSpawns, LabStations: labStationsForExport(walls), Doors: doorExports,
		NavNodes: navNodesForExport(lvl.NavNodes), Characters: charactersForExport(lvl.Characters), Materials: materials,
		LevelExits: levelExitsForExport(lvl.LevelExits), NextLevelID: lvl.NextLevelID,
	}, nil
}

// NockDoorScriptDownloadBaseURL is the real, absolute base every door's own script_url is built
// against -- hardcoded to match SHANKPIT's own native LEVEL_REGISTRY_BASE_URL convention
// (packages/world/level_boxes.h: "https://okemily.com/api/v1/shankpit-levels") rather than a
// runtime-configurable value: story_doors.h's own level_boxes_fetch_url shells out to real curl,
// which needs a real, absolute URL -- a relative path here would silently fail every door fetch.
const NockDoorScriptDownloadBaseURL = "https://okemily.com/api/v1/nock-door-scripts"

// doorsForExport resolves each door's own WallID into its real 0-based position within rootWalls
// -- NOT the door's own WallID and NOT the wall's own persisted Wall.ID, but its position in
// export order, since level_boxes.h's door parser indexes directly into the boxes it just parsed
// from walls[]. rootWalls must be lvl.Walls (pre-flatten, pre-renumber) -- root walls always
// occupy the first len(rootWalls) slots of Export's own final, renumbered walls slice, in the
// exact same relative order, so a position found here is already correct for the final array.
// A door whose wall_id no longer resolves (e.g. the wall was deleted after the door was attached
// -- validateDoors only catches this at save time, not for data saved before this pass existed)
// is silently skipped here rather than erroring Export, same real "an author's own stale
// reference mustn't break the whole level" discipline flattenObjects' own cycle/depth guards
// apply to a different real failure mode. Likewise, a since-deleted script_id is never checked
// here at all -- a since-deleted script_id (real ScriptID != 0 that no longer resolves server-
// side) still degrades gracefully via story_doors.h's own real, visible stderr line, so re-
// deriving the same check here server-side would be real, duplicate work for no additional
// safety. ScriptID == 0 is handled directly below now, not left to 404 -- see this function's
// own body comment.
// doorExportFor builds one real DoorExport for a resolved (boxIndex, scriptID) pair -- shared by
// doorsForExport (root-level doors) and Export's own composed-door pass (S479 follow-up, doors
// carried through flattenObjects) so the ScriptID==0 handling below can't drift between the two.
func doorExportFor(boxIndex int, scriptID int64) DoorExport {
	exp := DoorExport{BoxIndex: boxIndex}
	// ScriptID == 0 is the real "no script attached" state (found live, 2026-09-17: this used to
	// ALWAYS emit a script_url even at ScriptID 0 -- ".../nock-door-scripts/0/download", a real
	// 404 every time, so a door placed without explicitly writing+attaching a PARENA script
	// silently never worked, with zero visible feedback to the level author, on every platform
	// including the dedicated server. Leaving ScriptURL empty here is what tells the native
	// loader's own story_doors_init to use its real, working builtin proximity-open default
	// instead of attempting a dlopen that was always going to fail). A door WITH a real script
	// keeps behaving exactly as before -- this is additive, not a behavior change for anyone who
	// already attached one.
	if scriptID != 0 {
		exp.ScriptURL = fmt.Sprintf("%s/%d/download", NockDoorScriptDownloadBaseURL, scriptID)
	}
	return exp
}

func doorsForExport(doors []Door, rootWalls []Wall) []DoorExport {
	pos := make(map[int]int, len(rootWalls))
	for i, w := range rootWalls {
		pos[w.ID] = i
	}
	out := make([]DoorExport, 0, len(doors))
	for _, d := range doors {
		idx, ok := pos[d.WallID]
		if !ok {
			continue
		}
		out = append(out, doorExportFor(idx, d.ScriptID))
	}
	return out
}

// navNodesForExport resolves each node's own NeighborIDs into real 0-based positions within
// nodes -- NOT any node's own persisted id, but its position in export order, matching
// doorsForExport's own established BoxIndex convention exactly. Unlike doors (which resolve
// against rootWalls because a door's own position depends on flattening), nav nodes are never
// flattened -- they're exported directly from the root level's own authored NavNodes, no object-
// composition concept applies to them (a real, deliberate scope limit named in level_boxes.h's
// own LevelNavNode doc comment: nodes are a root-level-only concern, matching Door's own "root
// walls only" limit). A neighbor_id that no longer resolves (e.g. deleted after being linked,
// for data saved before validateNavNodes existed) is silently dropped from that node's own
// neighbor list rather than erroring Export, same real "a stale reference mustn't break the
// level" discipline doorsForExport already established.
func navNodesForExport(nodes []NavNode) []NavNodeExport {
	pos := make(map[int]int, len(nodes))
	for i, n := range nodes {
		pos[n.ID] = i
	}
	out := make([]NavNodeExport, 0, len(nodes))
	for _, n := range nodes {
		neighbors := make([]int, 0, len(n.NeighborIDs))
		for _, nid := range n.NeighborIDs {
			if idx, ok := pos[nid]; ok {
				neighbors = append(neighbors, idx)
			}
		}
		out = append(out, NavNodeExport{
			X: n.X, Y: n.Y, Z: n.Z, IsCover: n.IsCover,
			CoverDirX: n.CoverDirX, CoverDirZ: n.CoverDirZ, Neighbors: neighbors,
		})
	}
	return out
}

// charactersForExport is a plain field-for-field map -- unlike doorsForExport/navNodesForExport,
// a character has no cross-reference to resolve (no wall_id, no neighbor_ids), so there's no
// position-translation step here at all.
func charactersForExport(characters []Character) []CharacterExport {
	out := make([]CharacterExport, 0, len(characters))
	for _, c := range characters {
		out = append(out, CharacterExport{Role: c.Role, Kit: c.Kit, X: c.X, Y: c.Y, Z: c.Z})
	}
	return out
}

// levelExitsForExport is a plain field-for-field map -- same real "no cross-reference to resolve"
// simplicity charactersForExport already established.
func levelExitsForExport(exits []LevelExit) []LevelExitExport {
	out := make([]LevelExitExport, 0, len(exits))
	for _, e := range exits {
		out = append(out, LevelExitExport{X: e.X, Y: e.Y, Z: e.Z, Radius: e.Radius, TargetSpawnerID: e.TargetSpawnerID})
	}
	return out
}

// materialsForExport embeds every real, currently-defined material (S459-16) directly into the
// export document -- every material, not just the ones this particular level's own walls
// reference, since the real set stays small (a handful, not hundreds) and this way the native
// client always has the FULL real registry from one fetch, matching the founder's own "registries
// for everything" direction, without needing a second round-trip to a separate materials endpoint
// (also real and live, see shankpit_materials.go's own public handler, for a caller that wants
// just the registry on its own). s.Materials == nil (an older test/caller that never wired a
// MaterialStore in) is a real, valid state -- returns an empty slice, not an error; the native
// loader's own DefaultMaterialName fallback covers a level exported without any materials array.
func (s *LevelStore) materialsForExport(ctx context.Context) ([]MaterialExport, error) {
	if s.Materials == nil {
		return nil, nil
	}
	mats, err := s.Materials.ListMaterials(ctx)
	if err != nil {
		return nil, fmt.Errorf("shankpit: list materials for export: %w", err)
	}
	out := make([]MaterialExport, 0, len(mats))
	for _, m := range mats {
		me := MaterialExport{Name: m.Name, ShaderName: m.ShaderName, Specular: m.Specular, Shininess: m.Shininess, Friction: m.Friction, Density: m.Density}
		if m.TextureID != nil {
			me.TextureURL = fmt.Sprintf("/admin/nock/api/textures/%d/image", *m.TextureID)
		}
		out = append(out, me)
	}
	return out, nil
}

// ---- Buggy spawns (#464/#466) -------------------------------------------------------------------
// "the buggy should be placeable in levels via the buggy spawn widget tiles OR via an actual buggy
// placed in a level". A buggy spawn is a NAME CONVENTION on an ordinary wall, the same way a glTF
// node named door* becomes a door: a thin tile named buggy_spawn (facing yaw 0) or buggy_spawn_<deg>
// (buggy_spawn_90). Blender's duplicate suffix (buggy_spawn_90.001) is ignored. A level can hold the
// tile directly, or a widget can (a reusable "garage bay"); flattening carries the name through and
// adds the widget's own rotation to the yaw, so both routes land in the same export list. No schema
// change: the tile is a normal wall, so editing, undo, save, clone and glTF import all keep working.

// MaxBuggySpawns matches SHANKPIT's LEVEL_BOXES_MAX_BUGGY_SPAWNS (packages/world/level_boxes.h).
const MaxBuggySpawns = 16

const buggySpawnPrefix = "buggy_spawn"

// BuggySpawnExport is the native-loader-facing shape of one buggy spawn.
type BuggySpawnExport struct {
	X   float64 `json:"x"`
	Y   float64 `json:"y"`
	Z   float64 `json:"z"`
	Yaw float64 `json:"yaw"`
}

// IsBuggySpawnName reports whether a wall name marks a buggy spawn tile.
func IsBuggySpawnName(name string) bool {
	_, ok := buggySpawnYaw(name)
	return ok
}

// buggySpawnYaw parses buggy_spawn / buggy_spawn_<deg> (case-insensitive prefix). ok is false for any
// other name, including "buggy_spawner_x" (the char after the prefix must be end, '_', '.', ' ' or '-').
func buggySpawnYaw(name string) (float64, bool) {
	if len(name) < len(buggySpawnPrefix) || !strings.EqualFold(name[:len(buggySpawnPrefix)], buggySpawnPrefix) {
		return 0, false
	}
	rest := name[len(buggySpawnPrefix):]
	if rest == "" {
		return 0, true
	}
	switch rest[0] {
	case '_', '.', ' ', '-':
	default:
		return 0, false
	}
	rest = strings.TrimLeft(rest[1:], "_. ") // drop the one separator char; a '-' after it is a sign
	end := 0
	for end < len(rest) && (rest[end] >= '0' && rest[end] <= '9' || (end == 0 && rest[end] == '-')) {
		end++
	}
	if end == 0 {
		return 0, true
	}
	deg, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, true
	}
	return float64(((deg % 360) + 360) % 360), true
}

// rotatedBuggySpawnName leaves every ordinary name alone; a buggy spawn tile inside a placed widget or
// composed level gets the placement's rotation added to its yaw (normalised 0..359).
func rotatedBuggySpawnName(name string, worldRotY int) string {
	yaw, ok := buggySpawnYaw(name)
	if !ok || worldRotY%360 == 0 {
		return name
	}
	deg := ((int(yaw)+worldRotY)%360 + 360) % 360
	return fmt.Sprintf("%s_%d", buggySpawnPrefix, deg)
}

// buggySpawnsForExport lists a spawn per tile wall (final flattened, renumbered walls), in wall
// order. y is the tile's top surface, where the buggy's wheels will rest.
func buggySpawnsForExport(walls []Wall) []BuggySpawnExport {
	var out []BuggySpawnExport
	for _, w := range walls {
		yaw, ok := buggySpawnYaw(w.Name)
		if !ok {
			continue
		}
		out = append(out, BuggySpawnExport{X: w.X, Y: w.Y + w.SY/2, Z: w.Z, Yaw: yaw})
	}
	return out
}

// ---- Horse spawns -------------------------------------------------------------------------------
// The buggy tile's exact convention, on its own prefix: a thin wall named horse_spawn (facing yaw 0)
// or horse_spawn_<deg> (horse_spawn_90), placed in the level or inside a placed widget (flattening
// carries the name through and adds the placement's rotation to the yaw). A horse farm is therefore
// ordinary geometry plus a few of these pads -- no new editor concept, no schema change. SHANKPIT
// parses the exported list in packages/world/level_boxes.h and spawns a real HorseState per pad.

// MaxHorseSpawns matches SHANKPIT's LEVEL_BOXES_MAX_HORSE_SPAWNS.
const MaxHorseSpawns = 16

const horseSpawnPrefix = "horse_spawn"

// HorseSpawnExport is the native-loader-facing shape of one horse spawn.
type HorseSpawnExport struct {
	X   float64 `json:"x"`
	Y   float64 `json:"y"`
	Z   float64 `json:"z"`
	Yaw float64 `json:"yaw"`
}

// IsHorseSpawnName reports whether a wall name marks a horse spawn pad.
func IsHorseSpawnName(name string) bool {
	_, ok := horseSpawnYaw(name)
	return ok
}

// horseSpawnYaw parses horse_spawn / horse_spawn_<deg> (case-insensitive prefix). ok is false for any
// other name, including "horse_spawner_x" (the char after the prefix must be end, '_', '.', ' ' or '-').
func horseSpawnYaw(name string) (float64, bool) {
	if len(name) < len(horseSpawnPrefix) || !strings.EqualFold(name[:len(horseSpawnPrefix)], horseSpawnPrefix) {
		return 0, false
	}
	rest := name[len(horseSpawnPrefix):]
	if rest == "" {
		return 0, true
	}
	switch rest[0] {
	case '_', '.', ' ', '-':
	default:
		return 0, false
	}
	rest = strings.TrimLeft(rest[1:], "_. ")
	end := 0
	for end < len(rest) && (rest[end] >= '0' && rest[end] <= '9' || (end == 0 && rest[end] == '-')) {
		end++
	}
	if end == 0 {
		return 0, true
	}
	deg, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, true
	}
	return float64(((deg % 360) + 360) % 360), true
}

// horseSpawnsForExport lists a spawn per pad wall (final flattened, renumbered walls), in wall order.
// y is the pad's top surface, where the horse stands.
func horseSpawnsForExport(walls []Wall) []HorseSpawnExport {
	var out []HorseSpawnExport
	for _, w := range walls {
		yaw, ok := horseSpawnYaw(w.Name)
		if !ok {
			continue
		}
		out = append(out, HorseSpawnExport{X: w.X, Y: w.Y + w.SY/2, Z: w.Z, Yaw: yaw})
	}
	return out
}

// ---- Vehicle spawns -----------------------------------------------------------------------------
// The buggy tile's name convention, generalised to the whole roster: vehicle_spawn_<kind> (facing
// yaw 0) or vehicle_spawn_<kind>_<deg> (vehicle_spawn_heli_90). Kinds match SHANKPIT's own
// LEVEL_VEHICLE_* numbering (packages/world/level_boxes.h). The old buggy_spawn / buggy_spawn_<deg>
// names still work and are exported as kind "buggy", so nothing authored before this change moves.

// MaxVehicleSpawns matches SHANKPIT's LEVEL_BOXES_MAX_VEHICLE_SPAWNS.
const MaxVehicleSpawns = 24

// VehicleSpawnKinds are the kinds a wall name may carry, in SHANKPIT's numbering order.
// "police" is a rocket car in livery with a siren (SHANKPIT LEVEL_VEHICLE_POLICE) and "ice_cream" is the
// same airframe as a vendor truck with a jingle (LEVEL_VEHICLE_ICE_CREAM), each appended last in turn so
// every kind number this list mirrors keeps its meaning.
var VehicleSpawnKinds = []string{"buggy", "rocket", "heli", "recon", "fly", "plane", "police", "ice_cream"}

const vehicleSpawnPrefix = "vehicle_spawn"

// VehicleSpawnExport is the native-loader-facing shape of one vehicle spawn.
type VehicleSpawnExport struct {
	Kind string  `json:"kind"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	Z    float64 `json:"z"`
	Yaw  float64 `json:"yaw"`
}

func isVehicleSpawnKind(kind string) bool {
	for _, k := range VehicleSpawnKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// vehicleSpawnKindYaw parses vehicle_spawn_<kind>[_<deg>], and falls back to the legacy buggy_spawn
// form (kind "buggy"). ok is false for any other name, including "vehicle_spawner_3" (the char
// after the prefix must be end, '_', '.', ' ' or '-').
func vehicleSpawnKindYaw(name string) (string, float64, bool) {
	if yaw, ok := buggySpawnYaw(name); ok {
		return "buggy", yaw, true
	}
	if len(name) < len(vehicleSpawnPrefix) || !strings.EqualFold(name[:len(vehicleSpawnPrefix)], vehicleSpawnPrefix) {
		return "", 0, false
	}
	rest := name[len(vehicleSpawnPrefix):]
	if rest == "" {
		return "", 0, false
	}
	switch rest[0] {
	case '_', '.', ' ', '-':
	default:
		return "", 0, false
	}
	rest = strings.TrimLeft(rest[1:], "_. ")
	endKind := 0
	for endKind < len(rest) && rest[endKind] != '_' && rest[endKind] != '.' && rest[endKind] != ' ' {
		endKind++
	}
	kind := strings.ToLower(rest[:endKind])
	if !isVehicleSpawnKind(kind) {
		return "", 0, false
	}
	degText := strings.TrimLeft(rest[endKind:], "_. ")
	yaw := 0.0
	if degText != "" {
		end := 0
		for end < len(degText) && (degText[end] >= '0' && degText[end] <= '9' || (end == 0 && degText[end] == '-')) {
			end++
		}
		if end > 0 {
			if deg, err := strconv.Atoi(degText[:end]); err == nil {
				yaw = float64(((deg % 360) + 360) % 360)
			}
		}
	}
	return kind, yaw, true
}

// rotatedVehicleSpawnName leaves ordinary names alone and carries a placed widget's rotation into a
// vehicle spawn's yaw. A legacy buggy spawn stays a legacy buggy spawn.
// rotatedSpawnName is the one place a placed object's rotation reaches every spawn-tile convention:
// the vehicle list, the legacy buggy tile and the horse pads. Ordinary wall names are left alone.
func rotatedSpawnName(name string, worldRotY int) string {
	if worldRotY%360 == 0 {
		return name
	}
	if yaw, ok := horseSpawnYaw(name); ok {
		deg := ((int(yaw)+worldRotY)%360 + 360) % 360
		return fmt.Sprintf("%s_%d", horseSpawnPrefix, deg)
	}
	return rotatedVehicleSpawnName(name, worldRotY)
}

func rotatedVehicleSpawnName(name string, worldRotY int) string {
	kind, yaw, ok := vehicleSpawnKindYaw(name)
	if !ok || worldRotY%360 == 0 {
		return name
	}
	if kind == "buggy" && strings.HasPrefix(strings.ToLower(name), buggySpawnPrefix) {
		return rotatedBuggySpawnName(name, worldRotY)
	}
	deg := ((int(yaw)+worldRotY)%360 + 360) % 360
	return fmt.Sprintf("%s_%s_%d", vehicleSpawnPrefix, kind, deg)
}

// vehicleSpawnsForExport lists a spawn per tile wall, in wall order. y is the tile's top surface.
func vehicleSpawnsForExport(walls []Wall) []VehicleSpawnExport {
	var out []VehicleSpawnExport
	for _, w := range walls {
		kind, yaw, ok := vehicleSpawnKindYaw(w.Name)
		if !ok {
			continue
		}
		out = append(out, VehicleSpawnExport{Kind: kind, X: w.X, Y: w.Y + w.SY/2, Z: w.Z, Yaw: yaw})
	}
	return out
}

// MaxLabStations bounds the exported lab station list (the native loader's fixed array).
const MaxLabStations = 32

// LabStationKinds are the station kinds a wall name may carry: lab_<kind>[_anything].
var LabStationKinds = []string{"splice", "centrifuge", "vat", "fridge", "console", "pcr"}

// LabStationExport is one interactive lab station. y is the tile's top surface.
type LabStationExport struct {
	Kind string  `json:"kind"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	Z    float64 `json:"z"`
}

// labStationKind parses lab_<kind> (case-insensitive); the char after the kind must be end, '_', '.', ' ' or '-'.
func labStationKind(name string) (string, bool) {
	const prefix = "lab_"
	if len(name) < len(prefix) || !strings.EqualFold(name[:len(prefix)], prefix) {
		return "", false
	}
	rest := strings.ToLower(name[len(prefix):])
	for _, k := range LabStationKinds {
		if strings.HasPrefix(rest, k) {
			if len(rest) == len(k) || strings.ContainsRune("_. -", rune(rest[len(k)])) {
				return k, true
			}
		}
	}
	return "", false
}

// labStationsForExport lists a station per lab_* wall (final flattened walls), capped at MaxLabStations.
func labStationsForExport(walls []Wall) []LabStationExport {
	var out []LabStationExport
	for _, w := range walls {
		k, ok := labStationKind(w.Name)
		if !ok || len(out) >= MaxLabStations {
			continue
		}
		out = append(out, LabStationExport{Kind: k, X: w.X, Y: w.Y + w.SY/2, Z: w.Z})
	}
	return out
}

// FloorTint is a level's ground-plane colour and alpha, each 0..1.
type FloorTint struct {
	R float64 `json:"r"`
	G float64 `json:"g"`
	B float64 `json:"b"`
	A float64 `json:"a"`
}

func marshalFloorTint(t *FloorTint) string {
	if t == nil {
		return ""
	}
	b, _ := json.Marshal(t)
	return string(b)
}

func unmarshalFloorTint(s string) *FloorTint {
	if s == "" {
		return nil
	}
	var t FloorTint
	if json.Unmarshal([]byte(s), &t) != nil {
		return nil
	}
	return &t
}

// SetFloorTint (kanban #533) sets or clears (nil) a level's floor tint. Components must be in [0,1].
func (s *LevelStore) SetFloorTint(ctx context.Context, id int64, t *FloorTint) (*Level, error) {
	if t != nil {
		for _, v := range []float64{t.R, t.G, t.B, t.A} {
			if v < 0 || v > 1 || v != v {
				return nil, fmt.Errorf("shankpit: floor tint components must be in [0,1]")
			}
		}
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE shankpit_levels SET floor_tint_json = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, marshalFloorTint(t), id)
	if err != nil {
		return nil, fmt.Errorf("shankpit: set floor tint: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, fmt.Errorf("shankpit: level %d not found", id)
	}
	return s.GetLevel(ctx, id)
}
