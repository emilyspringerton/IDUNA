package shankpit

// Level extras and importing a level from its export (BIG_O quests 35 "Bring the Maps Home" and 36 "F1 Saves to NOCK").
//
// The SHANKPIT client's level format (packages/world/level_boxes.h) is wider than a shankpit_levels row: a level made
// or edited outside NOCK can carry chests, resource nodes, claim cells, a loft city, explicit vehicle/horse spawns, more
// characters than NOCK's cap, ... ImportExport turns an export document back into a registry level: what the row
// models goes into the row (so NOCK can edit it), everything else goes into shankpit_level_extras, and ExportDoc's
// MarshalJSON hands the extras back out on export. A round trip (export -> import -> export) therefore loses nothing
// the client reads, which is what lets the registry be restored from the client's baked copies and lets the game save a
// whole level (F1) instead of only its brick damage.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// ensureExtrasSchema creates the two tables of migration 202612190001 when a database never ran it (the hand-built
// schemas of older tests). IF NOT EXISTS makes it a no-op everywhere else.
func (s *LevelStore) ensureExtrasSchema(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS shankpit_level_extras (
		level_id INTEGER PRIMARY KEY, extra_json TEXT NOT NULL DEFAULT '{}', owner TEXT NOT NULL DEFAULT '');
	CREATE TABLE IF NOT EXISTS shankpit_registry_restores (
		bundle_sha TEXT PRIMARY KEY, ran_at TEXT NOT NULL, created INTEGER NOT NULL DEFAULT 0,
		skipped INTEGER NOT NULL DEFAULT 0, failed INTEGER NOT NULL DEFAULT 0, report_json TEXT NOT NULL DEFAULT '{}')`)
	if err != nil {
		return fmt.Errorf("shankpit: extras schema: %w", err)
	}
	return nil
}

// LevelExtras returns the stored extra export fields of a level and who saved it ("" for none).
func (s *LevelStore) LevelExtras(ctx context.Context, id int64) (map[string]json.RawMessage, string, error) {
	if err := s.ensureExtrasSchema(ctx); err != nil {
		return nil, "", err
	}
	var raw, owner string
	err := s.DB.QueryRowContext(ctx, `SELECT extra_json, owner FROM shankpit_level_extras WHERE level_id = ?`, id).Scan(&raw, &owner)
	if err == sql.ErrNoRows {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("shankpit: level extras: %w", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, "", fmt.Errorf("shankpit: decode level extras: %w", err)
	}
	return m, owner, nil
}

// SetLevelExtras replaces a level's extras (nil or empty and no owner removes the row).
func (s *LevelStore) SetLevelExtras(ctx context.Context, id int64, extra map[string]json.RawMessage, owner string) error {
	if err := s.ensureExtrasSchema(ctx); err != nil {
		return err
	}
	if len(extra) == 0 && owner == "" {
		_, err := s.DB.ExecContext(ctx, `DELETE FROM shankpit_level_extras WHERE level_id = ?`, id)
		return err
	}
	b, err := json.Marshal(extra)
	if err != nil {
		return fmt.Errorf("shankpit: marshal level extras: %w", err)
	}
	if extra == nil {
		b = []byte("{}")
	}
	_, err = s.DB.ExecContext(ctx, `INSERT INTO shankpit_level_extras (level_id, extra_json, owner) VALUES (?, ?, ?)
		ON CONFLICT(level_id) DO UPDATE SET extra_json = excluded.extra_json, owner = excluded.owner`, id, string(b), owner)
	if err != nil {
		return fmt.Errorf("shankpit: store level extras: %w", err)
	}
	return nil
}

// MarshalJSON writes the export in its struct order, then appends every extra field the export does not carry -- a
// level's own NOCK-authored data always wins over a stored copy, an extra only fills a gap. The order matters: the
// native client's loader (SHANKPIT level_boxes.h) finds a key by its first occurrence, so "name", "walls", ... must come
// before any extra that nests the same key (a material's "name", the loft city's "walls").
func (d ExportDoc) MarshalJSON() ([]byte, error) {
	type plain ExportDoc
	b, err := json.Marshal(plain(d))
	if err != nil || len(d.Extra) == 0 {
		return b, err
	}
	// walk the export's own keys in order: an empty one an extra can fill is filled in place
	dec := json.NewDecoder(bytes.NewReader(b))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	out := bytes.NewBuffer(make([]byte, 0, len(b)+256))
	out.WriteByte('{')
	seen := map[string]bool{}
	first := true
	put := func(k string, v []byte) {
		if !first {
			out.WriteByte(',')
		}
		first = false
		kb, _ := json.Marshal(k)
		out.Write(kb)
		out.WriteByte(':')
		out.Write(v)
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		seen[k] = true
		if x, ok := d.Extra[k]; ok && emptyJSON(v) && !emptyJSON(x) {
			v = x
		}
		put(k, v)
	}
	keys := make([]string, 0, len(d.Extra))
	for k := range d.Extra {
		if !seen[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		put(k, d.Extra[k])
	}
	out.WriteByte('}')
	return out.Bytes(), nil
}

func emptyJSON(v json.RawMessage) bool {
	t := bytes.TrimSpace(v)
	return len(t) == 0 || bytes.Equal(t, []byte("null")) || bytes.Equal(t, []byte("[]")) || bytes.Equal(t, []byte("{}"))
}

// nativeExportKeys are the export fields a shankpit_levels row (or the export's own derivation from it) already
// carries. Every other key of an imported export is an extra.
var nativeExportKeys = map[string]bool{
	"version": true, "id": true, "name": true, "width": true, "height": true, "depth": true,
	"ground_plane_enabled": true, "ground_plane_squares": true, "enclosed": true, "floor_tint": true,
	"brick_damage": true, "walls": true, "objects": true, "spawners": true, "characters": true, "level_exits": true,
	"nav_nodes": true, "next_level_id": true, "materials": true,
}

// ImportOptions steer ImportExport.
type ImportOptions struct {
	Name       string                    // the new level's name (must be unique)
	Collection string                    // "levels" (default) or "zombies"
	Owner      string                    // who saved it; "" for restored levels
	RemapLevel func(old int64) (int64, bool) // maps a ref_level_id in objects to this registry's id; nil = no objects
}

// ImportExport creates a registry level from an export document (the shape GET .../export returns, or a level file a
// client wrote). next_level_id is NOT set here (the caller remaps it once every level exists, see Restore). Lists over
// their NOCK cap, or that NOCK refuses, are kept as extras instead, so the client still gets them.
func (s *LevelStore) ImportExport(ctx context.Context, doc json.RawMessage, opt ImportOptions) (*Level, error) {
	var all map[string]json.RawMessage
	if err := json.Unmarshal(doc, &all); err != nil {
		return nil, fmt.Errorf("shankpit: import: not a level document: %w", err)
	}
	var d struct {
		Width              float64            `json:"width"`
		Height             float64            `json:"height"`
		Depth              float64            `json:"depth"`
		GroundPlaneEnabled flexBool           `json:"ground_plane_enabled"`
		GroundPlaneSquares int                `json:"ground_plane_squares"`
		Enclosed           flexBool           `json:"enclosed"`
		FloorTint          *FloorTint         `json:"floor_tint"`
		BrickDamage        []BrickCell        `json:"brick_damage"`
		Walls              []Wall             `json:"walls"`
		Objects            []LevelObject      `json:"objects"`
		Spawners           []Spawner          `json:"spawners"`
		Characters         []CharacterExport  `json:"characters"`
		LevelExits         []LevelExitExport  `json:"level_exits"`
		NavNodes           []NavNodeExport    `json:"nav_nodes"`
	}
	if err := json.Unmarshal(doc, &d); err != nil {
		return nil, fmt.Errorf("shankpit: import: %w", err)
	}
	extra := map[string]json.RawMessage{}
	for k, v := range all {
		if !nativeExportKeys[k] {
			extra[k] = v
		}
	}
	for i := range d.Walls {
		d.Walls[i].ID = i + 1
	}
	if d.GroundPlaneSquares < MinGroundPlaneSquares {
		d.GroundPlaneSquares = MinGroundPlaneSquares
	} else if d.GroundPlaneSquares > MaxGroundPlaneSquares {
		d.GroundPlaneSquares = MaxGroundPlaneSquares
	}
	var objects []LevelObject
	for i, o := range d.Objects {
		if o.RefLevelID != 0 {
			if opt.RemapLevel == nil {
				return nil, fmt.Errorf("shankpit: import: object %d references level %d, which this import cannot resolve", i, o.RefLevelID)
			}
			nid, ok := opt.RemapLevel(o.RefLevelID)
			if !ok {
				return nil, fmt.Errorf("shankpit: import: object %d references level %d, which is not in this registry", i, o.RefLevelID)
			}
			o.RefLevelID = nid
		} else if o.RefWidgetID != 0 {
			return nil, fmt.Errorf("shankpit: import: object %d references widget %d (widgets are not restored)", i, o.RefWidgetID)
		}
		o.ID = i + 1
		objects = append(objects, o)
	}
	chars := make([]Character, 0, len(d.Characters))
	for i, c := range d.Characters {
		chars = append(chars, Character{ID: i + 1, Role: c.Role, Kit: c.Kit, X: c.X, Y: c.Y, Z: c.Z})
	}
	exits := make([]LevelExit, 0, len(d.LevelExits))
	for i, e := range d.LevelExits {
		exits = append(exits, LevelExit{ID: i + 1, X: e.X, Y: e.Y, Z: e.Z, Radius: e.Radius, TargetSpawnerID: e.TargetSpawnerID})
	}
	nodes := make([]NavNode, 0, len(d.NavNodes))
	for i, n := range d.NavNodes {
		ids := make([]int, 0, len(n.Neighbors))
		for _, p := range n.Neighbors {
			ids = append(ids, p+1)
		}
		nodes = append(nodes, NavNode{ID: i + 1, X: n.X, Y: n.Y, Z: n.Z, IsCover: n.IsCover, CoverDirX: n.CoverDirX, CoverDirZ: n.CoverDirZ, NeighborIDs: ids})
	}
	spawners := d.Spawners
	for i := range spawners {
		spawners[i].ID = i + 1
	}
	lvl, err := s.CreateLevel(ctx, opt.Name, d.Width, d.Height, d.Depth, bool(d.GroundPlaneEnabled), d.GroundPlaneSquares,
		d.Walls, objects, spawners, nil, nodes, chars, exits, nil)
	if err != nil && !strings.Contains(err.Error(), "UNIQUE") {
		// NOCK refuses one of the lists (over its cap, a role it does not know, ...): keep them all as extras instead,
		// exactly as the client had them, and import the geometry.
		for _, k := range []string{"spawners", "characters", "level_exits", "nav_nodes"} {
			if v, ok := all[k]; ok {
				extra[k] = v
			}
		}
		lvl, err = s.CreateLevel(ctx, opt.Name, d.Width, d.Height, d.Depth, bool(d.GroundPlaneEnabled), d.GroundPlaneSquares,
			d.Walls, objects, nil, nil, nil, nil, nil, nil)
	}
	if err != nil {
		return nil, err
	}
	collection := CollectionLevels
	if opt.Collection == CollectionZombies {
		collection = CollectionZombies
	}
	dmg := d.BrickDamage
	if err := validateBrickDamage(dmg, len(d.Walls)); err != nil {
		dmg = nil
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE shankpit_levels SET enclosed = ?, floor_tint_json = ?, brick_damage_json = ?, collection = ? WHERE id = ?`,
		bool(d.Enclosed), marshalFloorTint(d.FloorTint), mustMarshalDamage(dmg), collection, lvl.ID); err != nil {
		return nil, fmt.Errorf("shankpit: import: %w", err)
	}
	if err := s.SetLevelExtras(ctx, lvl.ID, extra, opt.Owner); err != nil {
		return nil, err
	}
	return s.GetLevel(ctx, lvl.ID)
}

// flexBool reads true/false and also 1/0 (hand-written level files use both).
type flexBool bool

func (b *flexBool) UnmarshalJSON(v []byte) error {
	switch strings.TrimSpace(string(v)) {
	case "true", "1":
		*b = true
	case "false", "0", "null":
		*b = false
	default:
		return fmt.Errorf("not a boolean: %s", v)
	}
	return nil
}
