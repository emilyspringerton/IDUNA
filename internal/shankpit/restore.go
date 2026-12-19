package shankpit

// Registry restore (BIG_O quest 35 "Bring the Maps Home", 2026-12-19).
//
// The live SHANKPIT level registry was replaced by a fresh one (two levels left); SHANKPIT still holds every level --
// baked into its client and checked in as level files. SHANKPIT's scripts/registry_bundle.py gathers them into
// restore_bundle.json (embedded here), and Restore re-imports them: names, collections and flags (story start, queue
// default, zombie default) intact, next_level_id and composed objects repointed at the new ids, fields NOCK does not
// model kept as extras (level_extras.go). IDUNA applies the embedded bundle once on boot (RestoreEmbeddedOnce, recorded
// in shankpit_registry_restores by the bundle's sha256); an admin can re-run it (POST
// /admin/nock/api/shankpit-levels/restore). It never overwrites: a name the registry already has is left alone, and a
// flag only lands where no level holds it yet.

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

//go:embed restore_bundle.json
var embeddedRestoreBundle []byte

// RestoreBundle is restore_bundle.json.
type RestoreBundle struct {
	Version       int            `json:"version"`
	GeneratedFrom string         `json:"generated_from"`
	Levels        []RestoreLevel `json:"levels"`
}

// RestoreLevel is one level of a bundle: its export document plus what the registry row knew about it.
type RestoreLevel struct {
	OldID         int64           `json:"old_id"`
	Name          string          `json:"name"`
	Collection    string          `json:"collection"`
	StoryStart    bool            `json:"story_start"`
	DefaultQueue  bool            `json:"default_queue"`
	ZombieDefault bool            `json:"zombie_default"`
	Source        string          `json:"source"`
	Export        json.RawMessage `json:"export"`
}

// RestoreReport is what a restore did.
type RestoreReport struct {
	BundleSHA string            `json:"bundle_sha"`
	RanAt     string            `json:"ran_at"`
	Levels    int               `json:"levels"`
	Created   []string          `json:"created"`
	Skipped   []string          `json:"skipped"`          // the registry already had the name
	Failed    map[string]string `json:"failed,omitempty"` // name -> why
	Flags     []string          `json:"flags,omitempty"`  // "story_start bridge" ...
	Materials []string          `json:"materials,omitempty"`
}

// EmbeddedRestoreBundle parses the bundle compiled into this binary, and returns its sha256.
func EmbeddedRestoreBundle() (*RestoreBundle, string, error) {
	var b RestoreBundle
	if err := json.Unmarshal(embeddedRestoreBundle, &b); err != nil {
		return nil, "", fmt.Errorf("shankpit: restore bundle: %w", err)
	}
	sum := sha256.Sum256(embeddedRestoreBundle)
	return &b, hex.EncodeToString(sum[:]), nil
}

// RestoreEmbeddedOnce applies the embedded bundle unless this bundle was already applied. ran = false means it had.
func (s *LevelStore) RestoreEmbeddedOnce(ctx context.Context, now time.Time) (rep *RestoreReport, ran bool, err error) {
	b, sha, err := EmbeddedRestoreBundle()
	if err != nil {
		return nil, false, err
	}
	if err := s.ensureExtrasSchema(ctx); err != nil {
		return nil, false, err
	}
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM shankpit_registry_restores WHERE bundle_sha = ?`, sha).Scan(&n); err != nil {
		return nil, false, fmt.Errorf("shankpit: restore: %w", err)
	}
	if n > 0 {
		return nil, false, nil
	}
	rep, err = s.Restore(ctx, b, sha, now)
	return rep, err == nil, err
}

// RestoreEmbedded applies the embedded bundle now, whether or not it ran before (the admin route).
func (s *LevelStore) RestoreEmbedded(ctx context.Context, now time.Time) (*RestoreReport, error) {
	b, sha, err := EmbeddedRestoreBundle()
	if err != nil {
		return nil, err
	}
	return s.Restore(ctx, b, sha, now)
}

// LastRestore is the most recent recorded restore, nil if none.
func (s *LevelStore) LastRestore(ctx context.Context) (*RestoreReport, error) {
	if err := s.ensureExtrasSchema(ctx); err != nil {
		return nil, err
	}
	var raw string
	err := s.DB.QueryRowContext(ctx, `SELECT report_json FROM shankpit_registry_restores ORDER BY ran_at DESC LIMIT 1`).Scan(&raw)
	if err != nil {
		return nil, nil //nolint:nilerr // no row = never restored
	}
	var rep RestoreReport
	if err := json.Unmarshal([]byte(raw), &rep); err != nil {
		return nil, fmt.Errorf("shankpit: decode restore report: %w", err)
	}
	return &rep, nil
}

// Restore imports every level of b the registry does not already have by name, and records the run.
func (s *LevelStore) Restore(ctx context.Context, b *RestoreBundle, sha string, now time.Time) (*RestoreReport, error) {
	if err := s.ensureExtrasSchema(ctx); err != nil {
		return nil, err
	}
	rep := &RestoreReport{BundleSHA: sha, RanAt: now.UTC().Format(time.RFC3339), Levels: len(b.Levels), Failed: map[string]string{}}
	byName := map[string]int64{} // every level here, both collections
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name FROM shankpit_levels`)
	if err != nil {
		return nil, fmt.Errorf("shankpit: restore: %w", err)
	}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("shankpit: restore: %w", err)
		}
		byName[name] = id
	}
	rows.Close()
	newID := map[int64]int64{} // old registry id -> id here
	for _, lv := range b.Levels {
		if id, ok := byName[lv.Name]; ok && lv.OldID != 0 {
			newID[lv.OldID] = id
		}
	}
	rep.Materials = s.restoreMaterials(ctx, b)

	// Composed levels place other levels: import a level once every level it places exists. Each pass imports what it
	// can; a pass that imports nothing ends it, and whatever is left failed.
	pending := []RestoreLevel{}
	for _, lv := range b.Levels {
		if _, ok := byName[lv.Name]; ok {
			rep.Skipped = append(rep.Skipped, lv.Name)
			continue
		}
		pending = append(pending, lv)
	}
	created := map[string]RestoreLevel{}
	for len(pending) > 0 {
		var next []RestoreLevel
		for _, lv := range pending {
			if !refsReady(lv, newID) {
				next = append(next, lv)
				continue
			}
			l, err := s.ImportExport(ctx, lv.Export, ImportOptions{Name: lv.Name, Collection: lv.Collection,
				RemapLevel: func(old int64) (int64, bool) { id, ok := newID[old]; return id, ok }})
			if err != nil {
				rep.Failed[lv.Name] = err.Error()
				continue
			}
			byName[lv.Name] = l.ID
			if lv.OldID != 0 {
				newID[lv.OldID] = l.ID
			}
			created[lv.Name] = lv
			rep.Created = append(rep.Created, lv.Name)
		}
		if len(next) == len(pending) {
			for _, lv := range next {
				rep.Failed[lv.Name] = "places a level that is neither in the registry nor in the bundle"
			}
			break
		}
		pending = next
	}

	// next_level_id: repoint at the new ids (left unset when the level it named is not here)
	names := make([]string, 0, len(created))
	for n := range created {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		var d struct {
			Next *int64 `json:"next_level_id"`
		}
		if json.Unmarshal(created[n].Export, &d) == nil && d.Next != nil {
			if id, ok := newID[*d.Next]; ok && id != byName[n] {
				if _, err := s.DB.ExecContext(ctx, `UPDATE shankpit_levels SET next_level_id = ? WHERE id = ?`, id, byName[n]); err != nil {
					return nil, fmt.Errorf("shankpit: restore next_level_id: %w", err)
				}
			}
		}
	}
	// flags: only where nobody holds one yet, so a restore never takes a flag away from a level made since
	for _, n := range names {
		lv, id := created[n], byName[n]
		if lv.StoryStart && !s.anyFlag(ctx, `is_story_start = 1`) {
			if _, err := s.SetStoryStartLevel(ctx, id); err == nil {
				rep.Flags = append(rep.Flags, "story_start "+n)
			}
		}
		if lv.DefaultQueue && !s.anyFlag(ctx, `is_default_queue = 1`) {
			if _, err := s.SetDefaultQueueLevel(ctx, id); err == nil {
				rep.Flags = append(rep.Flags, "default_queue "+n)
			}
		}
		if lv.ZombieDefault && !s.anyFlag(ctx, `is_zombie_default = 1`) {
			if err := s.markZombieDefault(ctx, id); err == nil {
				rep.Flags = append(rep.Flags, "zombie_default "+n)
			}
		}
	}
	sort.Strings(rep.Skipped)
	body, _ := json.Marshal(rep)
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO shankpit_registry_restores (bundle_sha, ran_at, created, skipped, failed, report_json)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(bundle_sha) DO UPDATE SET ran_at = excluded.ran_at, created = excluded.created,
		skipped = excluded.skipped, failed = excluded.failed, report_json = excluded.report_json`,
		sha, rep.RanAt, len(rep.Created), len(rep.Skipped), len(rep.Failed), string(body)); err != nil {
		return nil, fmt.Errorf("shankpit: record restore: %w", err)
	}
	return rep, nil
}

func refsReady(lv RestoreLevel, newID map[int64]int64) bool {
	var d struct {
		Objects []LevelObject `json:"objects"`
	}
	if json.Unmarshal(lv.Export, &d) != nil {
		return true // ImportExport reports the bad document
	}
	for _, o := range d.Objects {
		if o.RefLevelID != 0 {
			if _, ok := newID[o.RefLevelID]; !ok {
				return false
			}
		}
	}
	return true
}

func (s *LevelStore) anyFlag(ctx context.Context, where string) bool {
	var n int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM shankpit_levels WHERE `+where).Scan(&n); err != nil {
		return true // unknown: do not take the flag
	}
	return n > 0
}

// restoreMaterials creates every material a bundled export embedded that the registry no longer has (walls name their
// material; without the row they fall back to the client's default look). Texture links are not restored.
func (s *LevelStore) restoreMaterials(ctx context.Context, b *RestoreBundle) []string {
	if s.Materials == nil {
		return nil
	}
	seen := map[string]bool{}
	var made []string
	for _, lv := range b.Levels {
		var d struct {
			Materials []MaterialExport `json:"materials"`
		}
		if json.Unmarshal(lv.Export, &d) != nil {
			continue
		}
		for _, m := range d.Materials {
			if m.Name == "" || seen[m.Name] {
				continue
			}
			seen[m.Name] = true
			if _, err := s.Materials.GetMaterialByName(ctx, m.Name); err == nil {
				continue
			}
			density := m.Density
			if density <= 0 {
				density = 1
			}
			if _, err := s.Materials.CreateMaterial(ctx, m.Name, m.ShaderName, nil, m.Specular, m.Shininess, m.Friction, density); err == nil {
				made = append(made, m.Name)
			}
		}
	}
	sort.Strings(made)
	return made
}
