// api.ts — typed client for /admin/nock/api, mirroring internal/nock.Project/Layer's own real
// JSON shape exactly (see IDUNA/internal/nock/project.go). Every call goes through the same Go
// Service the CLI (cmd/nock) calls too — this file has no logic of its own beyond building the
// right HTTP request, matching the "same shape CLI and GUI" design.
import type { KeyframeDoc } from './keyframes'

export interface Layer {
  name: string
  file: string
  opacity: number
  visible: boolean
  mask?: string
  /** Present only for a layer created by generateProcedural/AddProceduralLayer -- the saved
   * PARENA source that rendered it ("think GENERA OS": the source ships with the asset). */
  source?: string
  /** x/y/scale/rotation (S416-02, "the biggest real gap between NOCK v0 and an actual
   * Photoshop-shaped tool -- every layer is forced full-canvas today"). Omitted (undefined) on
   * a layer that's never been transformed -- treat missing/0 scale as 100 (unchanged), matching
   * Layer.EffectiveScale's own real Go-side convention. */
  x?: number
  y?: number
  scale?: number
  rotation?: number
}

export interface Project {
  name: string
  width: number
  height: number
  layers: Layer[]
}

const API_BASE = '/admin/nock/api'

async function req<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> =
    opts.body && !(opts.body instanceof FormData) ? { 'Content-Type': 'application/json' } : {}
  const res = await fetch(`${API_BASE}${path}`, {
    credentials: 'include',
    ...opts,
    headers: { ...headers, ...(opts.headers as Record<string, string> | undefined) },
  })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

const enc = encodeURIComponent

export const api = {
  listProjects: () => req<string[]>('/projects'),

  createProject: (name: string, width: number, height: number) =>
    req<Project>('/projects', { method: 'POST', body: JSON.stringify({ name, width, height }) }),

  getProject: (name: string) => req<Project>(`/projects/${enc(name)}`),

  deleteProject: (name: string) => req<void>(`/projects/${enc(name)}`, { method: 'DELETE' }),

  addLayer: (project: string, name: string, file: File) => {
    const form = new FormData()
    form.append('name', name)
    form.append('file', file)
    return req<Project>(`/projects/${enc(project)}/layers`, { method: 'POST', body: form })
  },

  removeLayer: (project: string, layer: string) =>
    req<Project>(`/projects/${enc(project)}/layers/${enc(layer)}`, { method: 'DELETE' }),

  setOpacity: (project: string, layer: string, opacity: number) =>
    req<Project>(`/projects/${enc(project)}/layers/${enc(layer)}/opacity`, {
      method: 'PATCH',
      body: JSON.stringify({ opacity }),
    }),

  setVisible: (project: string, layer: string, visible: boolean) =>
    req<Project>(`/projects/${enc(project)}/layers/${enc(layer)}/visible`, {
      method: 'PATCH',
      body: JSON.stringify({ visible }),
    }),

  moveLayer: (project: string, layer: string, delta: number) =>
    req<Project>(`/projects/${enc(project)}/layers/${enc(layer)}/move`, {
      method: 'PATCH',
      body: JSON.stringify({ delta }),
    }),

  setTransform: (project: string, layer: string, x: number, y: number, scale: number, rotation: number) =>
    req<Project>(`/projects/${enc(project)}/layers/${enc(layer)}/transform`, {
      method: 'PATCH',
      body: JSON.stringify({ x, y, scale, rotation }),
    }),

  setMask: (project: string, layer: string, file: File) => {
    const form = new FormData()
    form.append('file', file)
    return req<Project>(`/projects/${enc(project)}/layers/${enc(layer)}/mask`, { method: 'POST', body: form })
  },

  clearMask: (project: string, layer: string) =>
    req<Project>(`/projects/${enc(project)}/layers/${enc(layer)}/mask`, { method: 'DELETE' }),

  hueSat: (project: string, layer: string, brightness: number, saturation: number, hue: number) =>
    req<Project>(`/projects/${enc(project)}/layers/${enc(layer)}/hue-sat`, {
      method: 'PATCH',
      body: JSON.stringify({ brightness, saturation, hue }),
    }),

  sharpen: (project: string, layer: string, radius: number, sigma: number, amount: number) =>
    req<Project>(`/projects/${enc(project)}/layers/${enc(layer)}/sharpen`, {
      method: 'PATCH',
      body: JSON.stringify({ radius, sigma, amount }),
    }),

  addProcedural: (project: string, name: string, source: string) =>
    req<Project>(`/projects/${enc(project)}/procedural`, {
      method: 'POST',
      body: JSON.stringify({ name, source }),
    }),

  getProceduralSource: (project: string, layer: string) =>
    req<{ source: string }>(`/projects/${enc(project)}/layers/${enc(layer)}/procedural`),

  regenerateProcedural: (project: string, layer: string, source: string) =>
    req<Project>(`/projects/${enc(project)}/layers/${enc(layer)}/procedural`, {
      method: 'PATCH',
      body: JSON.stringify({ source }),
    }),

  addGradient: (project: string, name: string, from: string, to: string, direction: string) =>
    req<Project>(`/projects/${enc(project)}/gradient`, {
      method: 'POST',
      body: JSON.stringify({ name, from, to, direction }),
    }),

  resize: (project: string, width: number, height: number) =>
    req<Project>(`/projects/${enc(project)}/resize`, {
      method: 'PATCH',
      body: JSON.stringify({ width, height }),
    }),

  exportUrl: (project: string, format: 'png' | 'jpg' = 'png') =>
    `${API_BASE}/projects/${enc(project)}/export?format=${format}&_=${Date.now()}`,
}

// GenerateResult is a discriminated result for POST .../generate: the backend returns 201 with
// the updated Project on success, or 422 with {error, source} when the model's own generated
// source failed validation or didn't compile -- a real, expected outcome (asking an LLM to
// one-shot correct code in an unusual, restricted language subset), not something to hide behind
// a generic thrown error. Handled outside the generic `req` helper above so both shapes are
// real, typed results instead of one being buried in an Error's message string.
export type GenerateResult = { ok: true; project: Project } | { ok: false; error: string; source: string }

// ---- Texture library (real, SQLite-backed CRUD -- see internal/nock/texture_store.go) ----
// A "texture" here is a standalone, independent row: many master textures, not layers inside a
// Project, and not views-with-overrides of a shared master (the founder's own explicit
// difference from CarePyre's resume-clone model). See TEXTURES_BASE calls below.

export interface Texture {
  id: number
  name: string
  width: number
  height: number
  parena_source?: string
  prompt?: string
  created_at: string
  updated_at: string
}

export interface TextureSummary {
  id: number
  name: string
  width: number
  height: number
  has_source: boolean
  prompt?: string
  created_at: string
  updated_at: string
}

const TEXTURES_BASE = '/admin/nock/api/textures'

async function treq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = opts.body ? { 'Content-Type': 'application/json' } : {}
  const res = await fetch(`${TEXTURES_BASE}${path}`, { credentials: 'include', ...opts, headers })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export type TextureGenerateResult = { ok: true; texture: Texture } | { ok: false; error: string; source: string }

export const textures = {
  list: () => treq<TextureSummary[]>(''),
  get: (id: number) => treq<Texture>(`/${id}`),
  imageUrl: (id: number) => `${TEXTURES_BASE}/${id}/image?_=${Date.now()}`,
  rename: (id: number, name: string) => treq<Texture>(`/${id}`, { method: 'PATCH', body: JSON.stringify({ name }) }),
  delete: (id: number) => treq<void>(`/${id}`, { method: 'DELETE' }),
  clone: (id: number, name: string) => treq<Texture>(`/${id}/clone`, { method: 'POST', body: JSON.stringify({ name }) }),
  regenerate: (id: number, source: string) =>
    treq<Texture>(`/${id}/regenerate`, { method: 'PATCH', body: JSON.stringify({ source }) }),

  // createFromSource is the blank-slate PARENA path: no Vertex AI call, hand-written source
  // compiled+rendered server-side the exact same way regenerate() re-runs an edited one. A 400
  // here means a real compile/validation failure (validateProcTextureSource or a parena/javac
  // error) -- treq already turns a non-ok response into a thrown Error carrying that message.
  createFromSource: (name: string, width: number, height: number, source: string) =>
    treq<Texture>('', { method: 'POST', body: JSON.stringify({ name, width, height, source }) }),

  async generate(name: string, prompt: string, width: number, height: number): Promise<TextureGenerateResult> {
    const res = await fetch(`${TEXTURES_BASE}/generate`, {
      method: 'POST',
      credentials: 'include',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ name, prompt, width, height }),
    })
    const body = await res.json().catch(() => ({}))
    if (res.status === 201) return { ok: true, texture: body as Texture }
    if (res.status === 422) return { ok: false, error: body.error ?? 'generation failed', source: body.source ?? '' }
    throw new Error(`${res.status}: ${JSON.stringify(body)}`)
  },
}

// ---- NOCK animation repository (founder real-time, 2026-09-16: "need animation repository" /
// "ok I need to import quaternion assets nock tools drag and drop") -- real storage/browse layer
// for GOLDENBAND's own .gband/.gskel/.gmesh assets. See IDUNA/internal/nock/anim_store.go and
// gltf_convert.go for the real backend (server-side glTF conversion, no local gbtool needed for
// the drag-and-drop path). ----

// A row is really "a GOLDENBAND character asset" -- any real, non-empty combination of a mesh
// (has_mesh), a skeleton/rig (has_skel), and/or animation (has_animation). tick_rate/
// duration_ticks/num_channels/content_hash/manifest_json are only present when has_animation is
// true -- a bare mesh or bare rig (or a rigged mesh with no animation baked in yet) is real and
// legitimate on its own (fixed 2026-09-17: this used to hard-require animation data).
export interface Animation {
  id: number
  name: string
  tick_rate?: number
  duration_ticks?: number
  num_channels?: number
  content_hash?: string
  manifest_json?: string
  // skeleton_hash (2026-09-17) -- a real, hex sha256 of this row's own rig. The one real signal
  // used to check whether a separately-uploaded (or already-in-library) animation clip's own rig
  // actually matches before attaching it -- see the `attachAnimation*` calls below.
  skeleton_hash?: string
  source_location?: string
  created_at: string
  updated_at: string
}

export interface AnimationSummary {
  id: number
  name: string
  tick_rate?: number
  duration_ticks?: number
  num_channels?: number
  has_skel: boolean
  has_mesh: boolean
  has_animation: boolean
  skeleton_hash?: string
  source_location?: string
  created_at: string
  updated_at: string
}

const ANIMATIONS_BASE = '/admin/nock/api/animations'

async function animReq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = opts.body && !(opts.body instanceof FormData) ? { 'Content-Type': 'application/json' } : {}
  const res = await fetch(`${ANIMATIONS_BASE}${path}`, { credentials: 'include', ...opts, headers })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export const animations = {
  list: () => animReq<AnimationSummary[]>(''),
  get: (id: number) => animReq<Animation>(`/${id}`),
  rename: (id: number, name: string) => animReq<Animation>(`/${id}`, { method: 'PATCH', body: JSON.stringify({ name }) }),
  delete: (id: number) => animReq<void>(`/${id}`, { method: 'DELETE' }),
  clone: (id: number, name: string) => animReq<Animation>(`/${id}/clone`, { method: 'POST', body: JSON.stringify({ name }) }),
  downloadUrl: (id: number, kind: 'gband' | 'gskel' | 'gmesh') => `${ANIMATIONS_BASE}/${id}/${kind}`,

  // importGLTF is the real drag-and-drop path: one raw .glb (or embedded-buffer .gltf) file,
  // converted server-side -- no local gbtool run required first. additional_clips (2026-09-17,
  // founder confirmed a real multi-clip upload -- Quaternius's "Universal Animation Library" --
  // used to have every clip past the first silently discarded) lists any OTHER real, separately-
  // named animation clips the file also contained, each already created as its own row.
  importGLTF: (file: File, name: string, tickRate?: number) => {
    const form = new FormData()
    form.append('file', file)
    form.append('name', name)
    form.append('source_location', 'nock drag-and-drop')
    if (tickRate) form.append('tick_rate', String(tickRate))
    return animReq<Animation & { additional_clips?: { id: number; name: string }[] }>('/import-gltf', { method: 'POST', body: form })
  },

  // attachAnimation* (2026-09-17, founder real-time: "build fill in the gaps... you can add
  // animations to it later, either by uploading a separate file with the same rig") -- real
  // affordance for the exact promise this UI's own copy makes. Two ways in, matching the two
  // real backend paths: pick an existing library row that already has animation, or drop a fresh
  // glTF file with the motion baked in. Both merge onto the EXISTING row (same id) -- attaching
  // an animation to "the mannequin" still IS the mannequin afterward, not a new row.
  attachAnimationFromExisting: (id: number, sourceId: number) =>
    animReq<Animation>(`/${id}/attach-animation`, { method: 'POST', body: JSON.stringify({ source_id: sourceId }) }),
  attachAnimationFromFile: (id: number, file: File) => {
    const form = new FormData()
    form.append('file', file)
    return animReq<Animation>(`/${id}/attach-animation`, { method: 'POST', body: form })
  },

  // saveEditedGBand (2026-09-17, founder real-time: "lets build the animations editor - clone
  // then edit workflow") -- persists a real, founder-edited .gband (built client-side by
  // AnimationEditor.tsx via goldenband.ts's own encodeGBand) back onto an existing row.
  saveEditedGBand: (id: number, gbandDataBase64: string, manifestJSON: string) =>
    animReq<Animation>(`/${id}/gband`, { method: 'PATCH', body: JSON.stringify({ gband_data_base64: gbandDataBase64, manifest_json: manifestJSON }) }),

  // Animator + rig tools (2026-09-27, founder real-time: "we need a way to animate in NOCK also
  // we need the primatives for remapping a mesh onto a new rig") -- IDUNA's
  // internal/http/handlers/nock_animator.go.
  getKeyframes: (id: number, every = 5) => animReq<{ source: 'stored' | 'derived' | 'empty'; keyframes: KeyframeDoc }>(`/${id}/keyframes?every=${every}`),
  saveKeyframes: (id: number, keyframes: KeyframeDoc, opts: { name?: string; replace?: boolean }) =>
    animReq<Animation>(`/${id}/keyframes`, { method: 'POST', body: JSON.stringify({ keyframes, name: opts.name ?? '', replace: !!opts.replace }) }),
  boneMap: (id: number, targetId: number) => animReq<BoneMapReport>(`/${id}/bone-map?target=${targetId}`),
  remapMesh: (id: number, req: { target_id: number; name: string; mode: 'auto' | 'names' | 'proximity'; fit: boolean; bone_map?: Record<string, string> }) =>
    animReq<{ animation: Animation; report: RemapReport }>(`/${id}/remap-mesh`, { method: 'POST', body: JSON.stringify(req) }),
  retarget: (id: number, req: { target_id: number; name: string; bone_map?: Record<string, string> }) =>
    animReq<{ animation: Animation; report: RetargetReport }>(`/${id}/retarget`, { method: 'POST', body: JSON.stringify(req) }),
}

export interface BoneMapReport {
  map: Record<string, string>
  how: Record<string, 'exact' | 'canonical' | 'chain' | 'override'>
  unmapped_source: string[] | null
  unmapped_dest: string[] | null
}

export interface RemapReport {
  mode: string
  bone_map: BoneMapReport
  vertices_by_name: number
  vertices_proximity: number
  bind_mismatch: number
  fit_scale?: number
  warnings?: string[]
}

export interface RetargetReport {
  bone_map: BoneMapReport
  joints_animated: number
  height_ratio: number
  warnings?: string[]
}

// ---- NOCK door script repository (SHANKPIT Story System Phase 1, S459-81/82 -- founder
// real-time: "fill the gap in the designer can't write scripts"). Real PARENA source -> C ->
// .so, compiled server-side (IDUNA/internal/nock/door_script_compile.go). A compiled script is
// referenced from a level's own "doors" array via script_url, pointing at this same repository's
// public download route (packages/world/story_doors.h on the SHANKPIT side downloads+caches it
// at level load). ----

export interface DoorScript {
  id: number
  name: string
  parena_source: string
  created_at: string
  updated_at: string
}

export interface DoorScriptSummary {
  id: number
  name: string
  created_at: string
  updated_at: string
}

const DOOR_SCRIPTS_BASE = '/admin/nock/api/door-scripts'

async function doorScriptReq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = opts.body ? { 'Content-Type': 'application/json' } : {}
  const res = await fetch(`${DOOR_SCRIPTS_BASE}${path}`, { credentials: 'include', ...opts, headers })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export const doorScripts = {
  list: () => doorScriptReq<DoorScriptSummary[]>(''),
  get: (id: number) => doorScriptReq<DoorScript>(`/${id}`),
  create: (name: string, source: string) => doorScriptReq<DoorScript>('', { method: 'POST', body: JSON.stringify({ name, source }) }),
  regenerate: (id: number, source: string) => doorScriptReq<DoorScript>(`/${id}/regenerate`, { method: 'PATCH', body: JSON.stringify({ source }) }),
  delete: (id: number) => doorScriptReq<void>(`/${id}`, { method: 'DELETE' }),
  // downloadUrl is the real, PUBLIC route (nock_door_scripts_public.go) -- what a level's own
  // "doors" array script_url should actually point at; not gated behind admin auth since
  // SHANKPIT's own game server has no IDUNA login to present.
  downloadUrl: (id: number) => `/api/v1/nock-door-scripts/${id}/download`,
}

// ---- BRAWLPIT online level editor (S415-02/03, founder real-time: "get the brawlpit level
// editor online - web technologies - we already started building nock - can we finish building
// out some of that interface so we can kind of parlay it into an online brawlpit level editor?")
// ----
// Platform mirrors BRAWLPIT/packages/common/protocol.h's own real Platform2D struct exactly
// (x/y/w/h are world-unit floats; type 0=SOLID, 1=PASSTHROUGH) -- see
// IDUNA/internal/brawlpit/level_store.go's own matching Go struct.

export interface Platform {
  x: number
  y: number
  w: number
  h: number
  type: 0 | 1
}

// Guide mirrors IDUNA/internal/brawlpit/level_store.go's own real Guide struct exactly (S418-01,
// "NOCK — Guide-Based Snapping"). Guides are real level data (they save/load/clone with the
// level, see LevelStore.SaveGuides), but they are AUTHORING METADATA ONLY -- notice ExportDoc
// below has no guides field at all, matching the requirements doc's own explicit 1.4 contract
// ("the game client must never load or care about them"). Never add guides to ExportDoc.
export interface Guide {
  axis: 'horizontal' | 'vertical'
  coord: number
  locked: boolean
  is_mirror_axis: boolean
}

export interface Level {
  id: number
  name: string
  width: number
  height: number
  platforms: Platform[]
  guides: Guide[]
  created_at: string
  updated_at: string
}

export interface LevelSummary {
  id: number
  name: string
  width: number
  height: number
  platform_count: number
  created_at: string
  updated_at: string
}

const LEVELS_BASE = '/admin/nock/api/brawlpit-levels'

async function lreq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = opts.body ? { 'Content-Type': 'application/json' } : {}
  const res = await fetch(`${LEVELS_BASE}${path}`, { credentials: 'include', ...opts, headers })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export const levels = {
  list: () => lreq<LevelSummary[]>(''),
  get: (id: number) => lreq<Level>(`/${id}`),
  create: (name: string, width: number, height: number, platforms: Platform[]) =>
    lreq<Level>('', { method: 'POST', body: JSON.stringify({ name, width, height, platforms }) }),
  save: (id: number, width: number, height: number, platforms: Platform[]) =>
    lreq<Level>(`/${id}`, { method: 'PUT', body: JSON.stringify({ width, height, platforms }) }),
  rename: (id: number, name: string) => lreq<Level>(`/${id}`, { method: 'PATCH', body: JSON.stringify({ name }) }),
  delete: (id: number) => lreq<void>(`/${id}`, { method: 'DELETE' }),
  clone: (id: number, name: string) => lreq<Level>(`/${id}/clone`, { method: 'POST', body: JSON.stringify({ name }) }),
  exportUrl: (id: number) => `${LEVELS_BASE}/${id}/export?_=${Date.now()}`,
  // saveGuides is a real, separate call from `save` above -- ruler/guide edits are a genuinely
  // independent action from moving/resizing platforms (matches LevelStore.SaveGuides' own
  // separate-endpoint design on the Go side).
  saveGuides: (id: number, guides: Guide[]) => lreq<Level>(`/${id}/guides`, { method: 'PUT', body: JSON.stringify({ guides }) }),
}

// ---- SHANKPIT NOCK level editor v0 (EMILY/BACKLOG.md SECTION 459, founder real-time: "so v0 it
// and start working dont worry about the current levels lets just go full level select brawlpit
// repo exact model for now") ----
// Wall mirrors SHANKPIT/packages/map/map.h's own real Wall struct exactly (center x/y/z, FULL
// extents sx/sy/sz -- confirmed against map.c's own collision code, not min/max corners) -- see
// IDUNA/internal/shankpit/level_store.go's own matching Go struct.

export interface ShankpitWall {
  id: number
  x: number
  y: number
  z: number
  sx: number
  sy: number
  sz: number
  r: number
  g: number
  b: number
  friction: number
  // material (S459-16, founder real-time: "i think it makes sense to abstract into material
  // first so it cleanly translates into papercraft ... the default material is brick") -- empty
  // resolves to "brick" server-side (see internal/shankpit.DefaultMaterialName), matching every
  // pre-S459-16 wall's own real, existing data (no "material" key at all).
  material?: string
  // name (S490, founder real-time: "theres no way to find a lost cube if you put it inside a big
  // cube etc... i just need a list of the cubes and the ability to name them") -- pure authoring
  // convenience, optional, no default beyond falling back to "Cube #<id>" for display.
  name?: string
  // rot_x/rot_y/rot_z (founder real-time, 2026-10-04: "nock level editor needs rotate") --
  // Euler degrees, applied in three.js XYZ order. Absent/0 = axis-aligned (every pre-existing cube).
  rot_x?: number
  rot_y?: number
  rot_z?: number
  // ramp (founder real-time, 2026-10-04: "check a box on a cube to turn it into a ramp ... still a
  // cube behind the scenes") -- data stays a cube; the game renders/collides it as a wedge that
  // rises toward the cube's local +Z (aim with rotation).
  ramp?: boolean
  // style_id -- the cube style this cube follows (0/absent = none). The server overlays the
  // style's current material/colour/friction on load, so editing a style restyles every cube using it.
  style_id?: number
}

// ShankpitCubeStyle mirrors IDUNA/internal/shankpit.CubeStyle. level_id null = a GLOBAL style (any
// level can use it); otherwise a LOCAL style that belongs to that one level.
export interface ShankpitCubeStyle {
  id: number
  name: string
  level_id: number | null
  material: string
  r: number
  g: number
  b: number
  friction: number
}

const SHANKPIT_STYLES_BASE = '/admin/nock/api/shankpit-styles'

async function styreq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = opts.body ? { 'Content-Type': 'application/json' } : {}
  const res = await fetch(`${SHANKPIT_STYLES_BASE}${path}`, { credentials: 'include', ...opts, headers })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export const shankpitStyles = {
  list: (levelId: number | null) => styreq<ShankpitCubeStyle[]>(levelId ? `?level_id=${levelId}` : ''),
  create: (st: Omit<ShankpitCubeStyle, 'id'>) => styreq<ShankpitCubeStyle>('', { method: 'POST', body: JSON.stringify(st) }),
  update: (st: ShankpitCubeStyle) => styreq<ShankpitCubeStyle>(`/${st.id}`, { method: 'PUT', body: JSON.stringify(st) }),
  remove: (id: number) => styreq<void>(`/${id}`, { method: 'DELETE' }),
}

// buggySpawnTile (#464/#467) -- a buggy spawn is an ordinary thin wall NAMED buggy_spawn (facing yaw 0)
// or buggy_spawn_<degrees>; level export turns every such wall into a buggy spawn point at its top
// surface (IDUNA/internal/shankpit buggySpawnsForExport). The tile stays a visible amber pad. Put one
// in a level, or in a widget to make a reusable "garage bay" that carries its rotation with it.
// To change the facing, rename the wall (buggy_spawn_90 ...).
export function buggySpawnTile(id: number, at: { x: number; y: number; z: number }, friction: number): ShankpitWall {
  return { id, x: at.x, y: 0.1, z: at.z, sx: 4, sy: 0.2, sz: 6, r: 0.95, g: 0.7, b: 0.1, friction, name: 'buggy_spawn' }
}

// vehicleSpawnTile -- the buggy tile above, generalised to the whole roster now that a level can
// place a rocket car, a helicopter, both drones and the C-110 (IDUNA/internal/shankpit
// vehicleSpawnsForExport -> SHANKPIT packages/world/level_boxes.h vehicle_spawns). Same name
// convention, so widget flattening, rotation and the legacy buggy tiles all keep working:
// vehicle_spawn_<kind> (yaw 0) or vehicle_spawn_<kind>_<deg>. Only the pad's colour differs, so a
// garage bay reads at a glance.
export const VEHICLE_SPAWN_KINDS = ['buggy', 'rocket', 'heli', 'recon', 'fly', 'plane', 'police', 'ice_cream'] as const
export type VehicleSpawnKind = (typeof VEHICLE_SPAWN_KINDS)[number]

const VEHICLE_SPAWN_TINT: Record<VehicleSpawnKind, [number, number, number]> = {
  buggy: [0.95, 0.7, 0.1],
  rocket: [0.95, 0.3, 0.2],
  heli: [0.2, 0.75, 0.95],
  recon: [0.35, 0.85, 0.55],
  fly: [0.75, 0.6, 0.95],
  plane: [0.9, 0.9, 0.95],
  police: [0.15, 0.25, 0.85],
  ice_cream: [0.97, 0.85, 0.6],
}

export function vehicleSpawnTile(
  id: number,
  kind: VehicleSpawnKind,
  at: { x: number; y: number; z: number },
  friction: number,
): ShankpitWall {
  const [r, g, b] = VEHICLE_SPAWN_TINT[kind] ?? VEHICLE_SPAWN_TINT.buggy
  return { id, x: at.x, y: 0.1, z: at.z, sx: 4, sy: 0.2, sz: 8, r, g, b, friction, name: `vehicle_spawn_${kind}` }
}

// horseSpawnTile -- a horse spawn is the buggy tile's own convention on its own prefix: an ordinary
// thin wall NAMED horse_spawn (facing yaw 0) or horse_spawn_<degrees>. Level export turns every such
// wall into a horse spawn pad at its top surface (IDUNA/internal/shankpit horseSpawnsForExport), and
// SHANKPIT's scene_load spawns a real, rideable unicorn-skinned horse on it
// (packages/world/level_boxes.h horse_spawns). The tile stays a visible pale-green pad, normally laid
// inside a fenced paddock. To change the facing, rename the wall (horse_spawn_90 ...).
export function horseSpawnTile(id: number, at: { x: number; y: number; z: number }, friction: number): ShankpitWall {
  return { id, x: at.x, y: 0.1, z: at.z, sx: 4, sy: 0.2, sz: 6, r: 0.55, g: 0.9, b: 0.55, friction, name: 'horse_spawn' }
}

// ShankpitMaterial mirrors IDUNA/internal/shankpit.Material exactly (S459-16, founder real-time:
// "we will need the ability to add new materials and set their textures" / "registries for
// everything"). shader_name is a real, named reference into SHANKPIT's own compiled-in shader
// registry (packages/render/material_shaders.h) -- NEVER GLSL source stored here (founder: "build
// the shaders in to the native and then refer to the shaders from NOCK directly ... for now it
// will just be like the ffi names").
export interface ShankpitMaterial {
  id: number
  name: string
  shader_name: string
  texture_id?: number
  specular: number
  shininess: number
  // friction (S478b, founder real-time: "make the material friction stuff working per cube") --
  // real, live ground friction consumed by resolve_collision/apply_friction natively, not just a
  // rendering parameter like specular/shininess. Default 0.30 matches physics.h's own tuned
  // global FRICTION baseline.
  friction: number
  // density (kg/m^3, 2026-10-16, founder: "calculate mass of the different materials, have it
  // configurable on the NOCK material") -- mass density for SHANKPIT's destructible-brick rigid
  // bodies (a chunk that falls away weighs density x volume). 0 = unset: the game uses its own
  // per-kind default (brick 1900, concrete 2400, wood 600, glass 2500).
  density: number
  created_at: string
  updated_at: string
}

const SHANKPIT_MATERIALS_BASE = '/admin/nock/api/shankpit-materials'

async function mreq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = opts.body ? { 'Content-Type': 'application/json' } : {}
  const res = await fetch(`${SHANKPIT_MATERIALS_BASE}${path}`, { credentials: 'include', ...opts, headers })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export const shankpitMaterials = {
  list: () => mreq<ShankpitMaterial[]>(''),
  create: (
    name: string,
    specular: number,
    shininess: number,
    textureId: number | null,
    shaderName: string = 'standard',
    friction: number = 0.3,
    density: number = 0,
  ) =>
    mreq<ShankpitMaterial>('', {
      method: 'POST',
      body: JSON.stringify({ name, specular, shininess, texture_id: textureId, shader_name: shaderName, friction, density }),
    }),
  update: (
    id: number,
    specular: number,
    shininess: number,
    textureId: number | null,
    shaderName: string = 'standard',
    friction: number = 0.3,
    density?: number,
  ) =>
    mreq<ShankpitMaterial>(`/${id}`, {
      method: 'PUT',
      body: JSON.stringify({ specular, shininess, texture_id: textureId, shader_name: shaderName, friction, density }),
    }),
  delete: (id: number) => mreq<void>(`/${id}`, { method: 'DELETE' }),
}

// SHANKPIT_GRID_CELL_SIZE is the real, fixed, constant world-unit size of one ground-plane grid
// square -- matches IDUNA/internal/shankpit.GridCellSize (Go) and SHANKPIT's own real, already-
// existing `#define GRID_SIZE 50.0f` (apps/lobby/src/main.c) exactly, kept in sync by hand across
// this Go/C/TS boundary. See that Go constant's own doc comment for the full rationale (founder:
// "the squares are always the same size" / "shankpit has it built in that the grid lights up
// when you touch it... it would be great if we integrated with that").
export const SHANKPIT_GRID_CELL_SIZE = 50

// ShankpitLevelObject mirrors IDUNA/internal/shankpit.LevelObject exactly -- a level placed as a
// child object inside another level (S459-15, founder real-time: "i have this level 2222 -
// already i want to use it as an object - the whole level ... a map is a composition of levels",
// then "really a level and a map is the same thing - its like a smart document in photoshop where
// you have like a photoshop doc in a photoshop doc"). There is no separate Map type: any
// ShankpitLevel can hold objects. rot_y is snapped to 0/90/180/270 (founder: "snap rotate 90
// degree turns is good for now"). plane_visible/plane_solid are real, stored, forward-compatible
// per-instance overrides for the referenced level's own ground plane -- both default false
// (founder: "DEFAULTS TO OFF") and are NOT yet acted on by the backend's own flatten/export pass,
// see level_store.go's own flattenObjects doc comment for why.
export interface ShankpitLevelObject {
  id: number
  ref_level_id: number
  // ref_widget_id (S482, founder real-time: "make widget or something they are both objects but
  // widgets just dont show up in the levels menu") -- exactly one of ref_level_id/ref_widget_id
  // is ever set, never both. plane_visible/plane_solid below are meaningless for a widget
  // reference (a widget has no ground plane at all) and are simply ignored when this is set.
  ref_widget_id: number
  x: number
  y: number
  z: number
  rot_y: 0 | 90 | 180 | 270
  plane_visible: boolean
  plane_solid: boolean
}

// ShankpitSpawner mirrors IDUNA/internal/shankpit.Spawner exactly -- a real, author-placed spawn
// point (S459-58, founder real-time: "add spawners to nock so we can add spawners for ffa" /
// "actual make them team based but fall back to ffa" / "call it red team and blue team"). team
// uses SHANKPIT's own real, live TDMB_RED_TEAM=0/TDMB_BLUE_TEAM=1 convention
// (packages/simulation/local_game.h) -- -1 is the real FFA/"any team" sentinel. Deliberately
// distinct from Viewport3D's own pre-existing "spawner" marker (a per-session, unsaved authoring
// convenience for where new cubes appear) -- these are real, persisted, game-facing spawn points.
export type ShankpitSpawnerTeam = -1 | 0 | 1
export const SPAWNER_TEAM_FFA: ShankpitSpawnerTeam = -1
export const SPAWNER_TEAM_RED: ShankpitSpawnerTeam = 0
export const SPAWNER_TEAM_BLUE: ShankpitSpawnerTeam = 1

export interface ShankpitSpawner {
  id: number
  x: number
  y: number
  z: number
  yaw: number
  team: ShankpitSpawnerTeam
}

// ShankpitDoor mirrors IDUNA/internal/shankpit.Door exactly -- a real, author-attached
// scriptable door (Story System Phase 1, founder real-time, 2026-09-17: "how do i put doors in
// my levels?"). wall_id references one of THIS level's own root walls by its real ShankpitWall.id
// -- never a wall contributed by a nested composed object. script_id references a nock door
// script (see the `doorScripts` API above) -- resolved to that repository's real public download
// URL only at export time, never stored here.
export interface ShankpitDoor {
  id: number
  wall_id: number
  script_id: number
}

// ShankpitNavNode mirrors IDUNA/internal/shankpit.NavNode exactly -- a real, author-placed
// waypoint/cover node (founder real-time: "we are going to need a waypoint system in the levels
// and maps northstar it" / "continue filling in the gaps in our level editor"). cover_dir_x/z is
// the direction FROM the node AWAY FROM the obstacle providing cover (see SHANKPIT's own
// ai_nav.h doc comment for the real dot-product test this feeds) -- only meaningful when
// is_cover is true. neighbor_ids references OTHER ShankpitNavNode.id values within this same
// level, resolved to real array positions only at export time.
export interface ShankpitNavNode {
  id: number
  x: number
  y: number
  z: number
  is_cover: boolean
  cover_dir_x: number
  cover_dir_z: number
  neighbor_ids: number[]
}

// ShankpitCharacter mirrors IDUNA/internal/shankpit.Character exactly -- a real, author-placed
// story_ai NPC (STORY_SYSTEM_NORTHSTAR.md Phase 2's own "character" kind, founder real-time:
// "continue filling in the gaps in our level editor scriptable env characters etc"). role is the
// same integer AIRole value SHANKPIT's own story_ai_spawn_enemy takes -- see AI_ROLE_OPTIONS
// below for the real, hand-kept-in-sync label/value pairs. Only meaningful when the level loads
// in MODE_STORY/MODE_STORY_CAVE on the dedicated server.
export interface ShankpitCharacter {
  id: number
  role: number
  // kit (S492, founder real-time: "i have no control over what that is as the designer") -- which
  // of the 5 real robot models this character renders as, decoupled from role (behavior). See
  // KIT_OPTIONS below; 0 = auto (SHANKPIT's existing connection-order round-robin/witness_ai pick,
  // unchanged for every character that doesn't opt in).
  kit: number
  // EMPIRE unit layer (SHANKPIT packages/simulation/empire_units.h). archetype 0 = not an EMPIRE
  // unit: the character spawns exactly as it did before these fields existed (its role + kit). 1..6
  // are citizen / zombie / soldier / ally / guard / worker, and picking one picks the brain role, a
  // default skin and a faction -- that is the editor's "spawn a soldier" affordance. faction and
  // orders are -1 when unauthored, meaning "use the archetype's own"; orders 0 is a real value
  // ("takes no orders, does whatever its brain does").
  archetype?: number
  faction?: number
  orders?: number
  x: number
  y: number
  z: number
}

// ShankpitLevelExit mirrors IDUNA/internal/shankpit.LevelExit exactly -- a real, author-placed
// exit trigger volume (S473, STORY_LEVEL_SEQUENCING_NORTHSTAR.md Phase 1, founder real-time:
// "we need the loading points or whatever the opposite of the spawners is"). A player entering it
// server-side transitions to this LEVEL's own real next_level_id -- every exit volume in a level
// leads to the SAME next level (v0 is a chain, not a per-exit destination).
export interface ShankpitLevelExit {
  id: number
  x: number
  y: number
  z: number
  radius: number
  // target_spawner_id (S491, founder real-time -- GTA-style building interiors: "how can i
  // specify which spawner the exit leads to for the seamless experience of exiting the
  // building"). 0/absent = no specific target, the destination level's normal spawner selection
  // applies unchanged. References a Spawner.id in the level this level's own next_level_id
  // points at -- NOT this level's own spawners.
  target_spawner_id?: number
}

// AI_ROLE_OPTIONS -- real AIRole values, hand-kept in sync with SHANKPIT's own C enum
// (packages/simulation/story_ai.h) and IDUNA's own Go mirror (internal/shankpit.AIRole*
// constants) -- no shared schema exists across this Go/C/TS triple boundary, same established
// convention SHANKPIT_GRID_CELL_SIZE already uses elsewhere in this file.
export const AI_ROLE_OPTIONS: { value: number; label: string }[] = [
  { value: 0, label: 'Rift Hound' },
  { value: 1, label: 'Shambler Trooper' },
  { value: 2, label: 'Gore Brute' },
  { value: 3, label: 'Story Ally' },
  { value: 4, label: 'Guard' },
  { value: 5, label: 'Storm Caller' },
  { value: 6, label: 'Bombardier' },
  { value: 7, label: 'Relentless Pursuer' },
  { value: 8, label: 'Territorial Beast' },
  { value: 9, label: 'Blind Stalker' },
  // AI_ROLE_WANDERING_BOT (S492, founder real-time: "how do i stat to have different characters
  // like walking around the city and stuff - even just standing there and having their head turn
  // and look at you and they can say something or whatever"). Real, found-live gap: this role
  // already exists natively (AI_ROLE_WANDERING_BOT, packages/simulation/story_ai.h) and already
  // does almost exactly this -- turns to face + waves + dances when the player gets close, never
  // enters combat -- but was never actually exposed in this dropdown, so no NOCK designer could
  // ever select it. Purely additive; the native value (10) was always real, just unreachable.
  { value: 10, label: 'Wandering Bot (ambient, non-hostile)' },
  // AI_ROLE_MAGISTRATE (11) -- SHANKPIT's civic boss, added in the same pass as the native enum value
  // (packages/simulation/story_ai.h) and the Go mirror above: holds the bench instead of charging,
  // carries the magnum and holds the player in contempt (a real stun) with them in sight. Offered here
  // so a designer can actually author one -- a role missing from this list is a role nobody can place.
  { value: 11, label: 'Magistrate (civic boss)' },
]

// KIT_OPTIONS -- real AIKit values (S492), hand-kept in sync with SHANKPIT's own AIKit enum
// (packages/simulation/story_ai.h), IDUNA's own Go mirror (internal/shankpit.AIKit* constants),
// and apps/lobby/src/main.c's own kits[5] array order -- same established cross-boundary
// convention AI_ROLE_OPTIONS above uses. "Auto" preserves the pre-S492 look exactly.
export const KIT_OPTIONS: { value: number; label: string }[] = [
  { value: 0, label: 'Auto (round-robin, current behavior)' },
  { value: 1, label: 'Mannequin' },
  { value: 2, label: 'Stan' },
  { value: 3, label: 'Mike' },
  { value: 4, label: 'Leela' },
  { value: 5, label: 'George' },
]

// ARCHETYPE_OPTIONS -- EMPIRE units (SHANKPIT packages/simulation/empire_units.h). Each value is a
// complete thing to spawn: a brain role, a default skin, a faction and a set of orders. 0 keeps the
// pre-EMPIRE behaviour exactly (the Role + Kit selects above decide everything).
export const ARCHETYPE_OPTIONS: { value: number; label: string }[] = [
  { value: 0, label: 'None (role + kit only)' },
  { value: 1, label: 'Citizen' },
  { value: 2, label: 'Zombie' },
  { value: 3, label: 'Soldier' },
  { value: 4, label: 'Ally (Mike by default)' },
  { value: 5, label: 'Guard' },
  { value: 6, label: 'Worker' },
]

// Faction defaults to the archetype's own (-1), which is what makes "spawn a soldier" hostile and
// "spawn an ally" friendly without touching anything else. Overriding it is how a level author puts a
// soldier ON YOUR SIDE.
export const FACTION_OPTIONS: { value: number; label: string }[] = [
  { value: -1, label: "Archetype's own" },
  { value: 0, label: 'Neutral' },
  { value: 1, label: 'Ally' },
  { value: 2, label: 'Hostile' },
]

// The order mask, in the same bit values the level JSON and SHANKPIT's EU_ORDER_* use. Add them up: an
// ally that follows, explores, fights and gathers is 15. -1 keeps the archetype's own mask.
export const ORDER_OPTIONS: { value: number; label: string }[] = [
  { value: -1, label: "Archetype's own" },
  { value: 0, label: 'None (brain only)' },
  { value: 1, label: 'Follow' },
  { value: 2, label: 'Explore' },
  { value: 4, label: 'Engage' },
  { value: 8, label: 'Gather' },
  { value: 16, label: 'Claim' },
  { value: 32, label: 'Guard' },
  { value: 15, label: 'Follow + Explore + Engage + Gather (ally)' },
  { value: 52, label: 'Engage + Claim + Guard (soldier)' },
  { value: 63, label: 'All orders' },
]

export type ShankpitFloorTint = { r: number; g: number; b: number; a: number }

export interface ShankpitLevel {
  id: number
  name: string
  width: number
  height: number
  depth: number
  ground_plane_enabled: boolean
  ground_plane_squares: number
  // enclosed (S493, founder real-time: "theres not much difference between having lights on and
  // not having lights - its still basically illuminated in this totally enclosed level"). A real
  // per-level lighting hint -- when true, the native client switches to a real interior lighting
  // preset (zero outdoor sky-fill) so real darkness and real per-fixture point lights actually
  // matter. Toggled via a dedicated setEnclosed API call, not part of the main save payload --
  // see shankpitLevels.setEnclosed's own doc comment.
  enclosed: boolean
  // floor_tint (#533): per-level ground-plane colour + alpha (0..1), null = engine default; own endpoint like enclosed
  floor_tint?: ShankpitFloorTint | null
  walls: ShankpitWall[]
  objects: ShankpitLevelObject[]
  spawners: ShankpitSpawner[]
  doors: ShankpitDoor[]
  nav_nodes: ShankpitNavNode[]
  characters: ShankpitCharacter[]
  // level_exits / next_level_id (S473) -- see ShankpitLevelExit's own doc comment. next_level_id
  // is nullable: no value is a real, honest "end of the story" or "not part of a chain" state.
  level_exits: ShankpitLevelExit[]
  next_level_id: number | null
  // is_story_start (S473) -- exactly one level is the real, global MODE_STORY entry level at a
  // time, same real "exactly one" shape is_default_queue below already uses.
  is_story_start: boolean
  // ZOMBIES repository: collection is "levels" | "zombies"; exactly one zombies level is the sandbox default
  collection?: string
  is_zombie_default?: boolean
  // is_default_queue (S459-41, founder real-time: "need to add an option to shankpit levels to
  // set a level as default for queue") -- exactly one level is the real, global QUEUE default at
  // a time, same real shape ShankpitSpray's own is_default already uses.
  is_default_queue: boolean
  created_at: string
  updated_at: string
}

export interface ShankpitLevelSummary {
  id: number
  name: string
  width: number
  height: number
  depth: number
  ground_plane_enabled: boolean
  ground_plane_squares: number
  wall_count: number
  object_count: number
  spawner_count: number
  door_count: number
  nav_node_count: number
  character_count: number
  level_exit_count: number
  is_story_start: boolean
  // ZOMBIES repository: collection is "levels" | "zombies"; exactly one zombies level is the sandbox default
  collection?: string
  is_zombie_default?: boolean
  is_default_queue: boolean
  created_at: string
  updated_at: string
}

const SHANKPIT_LEVELS_BASE = '/admin/nock/api/shankpit-levels'

async function sreq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = opts.body ? { 'Content-Type': 'application/json' } : {}
  const res = await fetch(`${SHANKPIT_LEVELS_BASE}${path}`, { credentials: 'include', ...opts, headers })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export const shankpitLevels = {
  list: (collection?: string) => sreq<ShankpitLevelSummary[]>(collection ? `?collection=${collection}` : ''),
  get: (id: number) => sreq<ShankpitLevel>(`/${id}`),
  create: (
    name: string,
    width: number,
    height: number,
    depth: number,
    groundPlaneEnabled: boolean,
    groundPlaneSquares: number,
    walls: ShankpitWall[],
    objects: ShankpitLevelObject[],
    spawners: ShankpitSpawner[],
    doors: ShankpitDoor[],
    navNodes: ShankpitNavNode[],
    characters: ShankpitCharacter[],
    levelExits: ShankpitLevelExit[],
    nextLevelId: number | null,
  ) =>
    sreq<ShankpitLevel>('', {
      method: 'POST',
      body: JSON.stringify({
        name,
        width,
        height,
        depth,
        ground_plane_enabled: groundPlaneEnabled,
        ground_plane_squares: groundPlaneSquares,
        walls,
        objects,
        spawners,
        doors,
        nav_nodes: navNodes,
        characters,
        level_exits: levelExits,
        next_level_id: nextLevelId,
      }),
    }),
  save: (
    id: number,
    width: number,
    height: number,
    depth: number,
    groundPlaneEnabled: boolean,
    groundPlaneSquares: number,
    walls: ShankpitWall[],
    objects: ShankpitLevelObject[],
    spawners: ShankpitSpawner[],
    doors: ShankpitDoor[],
    navNodes: ShankpitNavNode[],
    characters: ShankpitCharacter[],
    levelExits: ShankpitLevelExit[],
    nextLevelId: number | null,
  ) =>
    sreq<ShankpitLevel>(`/${id}`, {
      method: 'PUT',
      body: JSON.stringify({
        width,
        height,
        depth,
        ground_plane_enabled: groundPlaneEnabled,
        ground_plane_squares: groundPlaneSquares,
        walls,
        objects,
        spawners,
        doors,
        nav_nodes: navNodes,
        characters,
        level_exits: levelExits,
        next_level_id: nextLevelId,
      }),
    }),
  rename: (id: number, name: string) => sreq<ShankpitLevel>(`/${id}`, { method: 'PATCH', body: JSON.stringify({ name }) }),
  delete: (id: number) => sreq<void>(`/${id}`, { method: 'DELETE' }),
  clone: (id: number, name: string) => sreq<ShankpitLevel>(`/${id}/clone`, { method: 'POST', body: JSON.stringify({ name }) }),
  exportUrl: (id: number) => `${SHANKPIT_LEVELS_BASE}/${id}/export?_=${Date.now()}`,
  setDefaultQueue: (id: number) => sreq<ShankpitLevel>(`/${id}/default-queue`, { method: 'PATCH' }),
  // setStoryStart (S473) -- mirrors setDefaultQueue above exactly.
  setStoryStart: (id: number) => sreq<ShankpitLevel>(`/${id}/story-start`, { method: 'PATCH' }),
  // setZombieDefault -- "set for zombies": copies a main-registry level into the zombies repository and flags it as the sandbox level.
  setZombieDefault: (id: number) => sreq<ShankpitLevel>(`/${id}/zombie-default`, { method: 'PATCH' }),
  setFloorTint: (id: number, floor_tint: ShankpitFloorTint | null) =>
    sreq<ShankpitLevel>(`/${id}/floor-tint`, { method: 'PATCH', body: JSON.stringify({ floor_tint }) }),
  // setEnclosed (S493) -- unlike setDefaultQueue/setStoryStart above (exclusive "set THIS one"
  // toggles, no body), enclosed is a plain per-level on/off flag, so this takes the desired state.
  setEnclosed: (id: number, enclosed: boolean) =>
    sreq<ShankpitLevel>(`/${id}/enclosed`, { method: 'PATCH', body: JSON.stringify({ enclosed }) }),
  // importGltf (#462/#463) -- convert a Blender glTF export into walls (+ doors for door*-named
  // nodes) WITHOUT saving: the editor merges the result into the level being edited. Pick the .glb,
  // or the .gltf together with its .bin/textures (Blender's "glTF Separate"); the first .glb/.gltf
  // is the document, everything else is sent as a resource and matched by file name server-side.
  async importGltf(files: File[], scale: number): Promise<{ walls: ShankpitWall[]; doors: ShankpitDoor[] }> {
    const main = files.find((f) => /\.(glb|gltf|stl)$/i.test(f.name))
    if (!main) throw new Error('Pick a .glb, .stl, or a .gltf with its .bin (Blender: File > Export > glTF 2.0)')
    const form = new FormData()
    form.append('file', main)
    for (const f of files) if (f !== main) form.append('resource', f, f.name)
    form.append('scale', String(scale))
    const res = await fetch(`${SHANKPIT_LEVELS_BASE}/import-gltf`, { method: 'POST', credentials: 'include', body: form })
    if (!res.ok) {
      const text = await res.text().catch(() => res.statusText)
      throw new Error(`${res.status}: ${text}`)
    }
    return (await res.json()) as { walls: ShankpitWall[]; doors: ShankpitDoor[] }
  },
}

// ---- SHANKPIT Widgets (S482, founder real-time: "i dont want to make doors be levels please -
// make widget or something they are both objects but widgets just dont show up in the levels
// menu and the geometry of the widget shows up not the geometry of the underlying level under
// the widget - there should be no ground plane and no dimension in the widget - a level is a
// dimension - a widget is just a widget") -- a real, separate registry from shankpit_levels:
// walls + doors only, no dimension, no ground plane, never listed alongside levels. ----

export interface ShankpitWidget {
  id: number
  name: string
  walls: ShankpitWall[]
  doors: ShankpitDoor[]
  created_at: string
  updated_at: string
}

export interface ShankpitWidgetSummary {
  id: number
  name: string
  wall_count: number
  door_count: number
  created_at: string
  updated_at: string
}

const SHANKPIT_WIDGETS_BASE = '/admin/nock/api/shankpit-widgets'

async function wreq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = opts.body ? { 'Content-Type': 'application/json' } : {}
  const res = await fetch(`${SHANKPIT_WIDGETS_BASE}${path}`, { credentials: 'include', ...opts, headers })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export const shankpitWidgets = {
  list: () => wreq<ShankpitWidgetSummary[]>(''),
  get: (id: number) => wreq<ShankpitWidget>(`/${id}`),
  create: (name: string, walls: ShankpitWall[], doors: ShankpitDoor[]) =>
    wreq<ShankpitWidget>('', { method: 'POST', body: JSON.stringify({ name, walls, doors }) }),
  save: (id: number, walls: ShankpitWall[], doors: ShankpitDoor[]) =>
    wreq<ShankpitWidget>(`/${id}`, { method: 'PUT', body: JSON.stringify({ walls, doors }) }),
  delete: (id: number) => wreq<void>(`/${id}`, { method: 'DELETE' }),

  // importGltf -- the NOCK glTF importer -> SHANKPIT widget bridge: the same .glb/.gltf the
  // Animations tab accepts, one box wall per mesh node (world-space bounds), "door*"-named nodes
  // become doors. Multipart, so it can't go through wreq's JSON path.
  async importGltf(files: File[], name: string, scale: number): Promise<ShankpitWidget> {
    const main = files.find((f) => /\.(glb|gltf|stl)$/i.test(f.name))
    if (!main) throw new Error('Pick a .glb, .stl, or a .gltf with its .bin (Blender: File > Export > glTF 2.0)')
    const form = new FormData()
    form.append('file', main)
    for (const f of files) if (f !== main) form.append('resource', f, f.name)
    form.append('name', name)
    form.append('scale', String(scale))
    const res = await fetch(`${SHANKPIT_WIDGETS_BASE}/import-gltf`, { method: 'POST', credentials: 'include', body: form })
    if (!res.ok) {
      const text = await res.text().catch(() => res.statusText)
      throw new Error(`${res.status}: ${text}`)
    }
    return (await res.json()) as ShankpitWidget
  },
}

// ---- SHANKPIT sprays (S459-19, founder real-time: "can we implement sprays? ... export to spray
// goes to sprays registry same treatment ... we need a nock sprays interface right now just to
// set the default") ----

export interface ShankpitSpray {
  id: number
  name: string
  width: number
  height: number
  is_default: boolean
  created_at: string
  updated_at: string
}

const SHANKPIT_SPRAYS_BASE = '/admin/nock/api/shankpit-sprays'

async function sprreq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = opts.body ? { 'Content-Type': 'application/json' } : {}
  const res = await fetch(`${SHANKPIT_SPRAYS_BASE}${path}`, { credentials: 'include', ...opts, headers })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export const shankpitSprays = {
  list: () => sprreq<ShankpitSpray[]>(''),
  imageUrl: (id: number) => `${SHANKPIT_SPRAYS_BASE}/${id}/image?_=${Date.now()}`,
  create: (name: string, width: number, height: number, pngBase64: string) =>
    sprreq<ShankpitSpray>('', { method: 'POST', body: JSON.stringify({ name, width, height, png_base64: pngBase64 }) }),
  setDefault: (id: number) => sprreq<ShankpitSpray>(`/${id}/default`, { method: 'PATCH' }),
  delete: (id: number) => sprreq<void>(`/${id}`, { method: 'DELETE' }),

  // exportProjectToSpray -- the real target of the Projects tab's own "Export to Spray" button:
  // fetches the project's already-rendered composite PNG (the exact same export the "Export PNG"
  // link downloads) and posts it straight to the sprays registry as a new, independent row.
  async exportProjectToSpray(projectName: string, width: number, height: number, sprayName: string): Promise<ShankpitSpray> {
    const res = await fetch(api.exportUrl(projectName, 'png'), { credentials: 'include' })
    if (!res.ok) throw new Error(`${res.status}: failed to fetch project export`)
    const blob = await res.blob()
    const buf = await blob.arrayBuffer()
    let binary = ''
    const bytes = new Uint8Array(buf)
    for (let i = 0; i < bytes.length; i++) binary += String.fromCharCode(bytes[i])
    const base64 = btoa(binary)
    return shankpitSprays.create(sprayName, width, height, base64)
  },
}

export async function generateProcedural(project: string, name: string, prompt: string): Promise<GenerateResult> {
  const res = await fetch(`${API_BASE}/projects/${enc(project)}/generate`, {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ name, prompt }),
  })
  const body = await res.json().catch(() => ({}))
  if (res.status === 201) return { ok: true, project: body as Project }
  if (res.status === 422) return { ok: false, error: body.error ?? 'generation failed', source: body.source ?? '' }
  throw new Error(`${res.status}: ${JSON.stringify(body)}`)
}

// ---- BRAWLPIT RL checkpoint registry (S420/S421) ----
// A "checkpoint" here is a real, uploaded RL training snapshot -- see
// IDUNA/internal/brawlpit/checkpoint_store.go's own doc comment. List/download are real, public
// GETs at /api/v1/brawlpit-checkpoints (a different base path than the admin /admin/nock/api/
// surface every other NOCK feature uses, matching S420's own real trust-level split: uploading
// is an M2M training-pipeline action, but BROWSING the registry and SELECTING an opponent are a
// real, human, in-NOCK action -- see AiOpponents.tsx).

export interface Checkpoint {
  id: number
  name: string
  role: string
  generation: number
  elo: number
  source_location: string
  filename: string
  sha256: string
  size_bytes: number
  is_active_opponent: boolean
  has_weights: boolean
  weights_size_bytes: number
  weights_sha256: string
  // S428, founder real-time: "i want to reset training but not include certain models from the
  // registry - can you add a checkbox to the registry backend to disable those models from the
  // league?" -- a real, reversible, per-checkpoint exclusion flag, distinct from
  // is_active_opponent (one global in-game selection).
  is_disabled: boolean
  created_at: string
}

const CHECKPOINTS_BASE = '/api/v1/brawlpit-checkpoints'
const CHECKPOINTS_ADMIN_BASE = '/admin/nock/api/brawlpit-checkpoints'

async function creq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const res = await fetch(`${CHECKPOINTS_BASE}${path}`, { credentials: 'include', ...opts })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  return (await res.json()) as T
}

export const checkpoints = {
  list: (role?: string) => creq<Checkpoint[]>(role ? `?role=${enc(role)}` : ''),
  getActive: () => creq<Checkpoint | null>('/active'),
  // activate is the one write action a human makes through this UI -- admin-gated, a genuinely
  // different route/trust level from the public list/getActive reads above (see main.go's own
  // real routing split).
  activate: (id: number) =>
    fetch(`${CHECKPOINTS_ADMIN_BASE}/${id}/activate`, { method: 'PATCH', credentials: 'include' }).then(async (res) => {
      if (!res.ok) throw new Error(`${res.status}: ${await res.text().catch(() => res.statusText)}`)
      return (await res.json()) as Checkpoint
    }),
  // setDisabled is the real checkbox backend (S428) -- same admin-gated trust level as activate.
  // A disabled checkpoint stays fully visible/re-enable-able here; training/resume/bot-pool logic
  // is what actually skips it (scripts/rl_train_packet.py, scripts/rl_bot_pool.py).
  setDisabled: (id: number, disabled: boolean) =>
    fetch(`${CHECKPOINTS_ADMIN_BASE}/${id}/disable`, {
      method: 'PATCH',
      credentials: 'include',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ disabled }),
    }).then(async (res) => {
      if (!res.ok) throw new Error(`${res.status}: ${await res.text().catch(() => res.statusText)}`)
      return (await res.json()) as Checkpoint
    }),
}

// --- SHANKPIT RL checkpoint registry (S459-49) ---
//
// Founder real-time: "bring in the bot registry affordances on NOCK all the same - ability to
// disable - hide disabled - set default (defer this...) - for shankpit". Mirrors the Checkpoint/
// checkpoints shape immediately above field-for-field, scoped down to match
// internal/shankpit/checkpoint_store.go's own real, deliberate scope-down (no weights/has_weights
// -- no SHANKPIT native-inference export exists yet).
export interface ShankpitCheckpoint {
  id: number
  name: string
  role: string
  generation: number
  elo: number
  source_location: string
  filename: string
  sha256: string
  size_bytes: number
  is_active_opponent: boolean
  is_disabled: boolean
  created_at: string
}

const SHANKPIT_CHECKPOINTS_BASE = '/api/v1/shankpit-checkpoints'
const SHANKPIT_CHECKPOINTS_ADMIN_BASE = '/admin/nock/api/shankpit-checkpoints'

async function screq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const res = await fetch(`${SHANKPIT_CHECKPOINTS_BASE}${path}`, { credentials: 'include', ...opts })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  return (await res.json()) as T
}

export const shankpitCheckpoints = {
  list: (role?: string) => screq<ShankpitCheckpoint[]>(role ? `?role=${enc(role)}` : ''),
  getActive: () => screq<ShankpitCheckpoint | null>('/active'),
  // activate: real endpoint, wired server-side -- but per the founder's own explicit "set default
  // (defer this...)" instruction, ShankpitAiOpponents.tsx does NOT call this yet; the button shows
  // a DaisyUI "not implemented" alert instead. Exported here so flipping that stub to a real call
  // later needs no new API-client code.
  activate: (id: number) =>
    fetch(`${SHANKPIT_CHECKPOINTS_ADMIN_BASE}/${id}/activate`, { method: 'PATCH', credentials: 'include' }).then(async (res) => {
      if (!res.ok) throw new Error(`${res.status}: ${await res.text().catch(() => res.statusText)}`)
      return (await res.json()) as ShankpitCheckpoint
    }),
  // setDisabled is real and wired into the UI now (the founder's own instruction only deferred
  // "set default", not disable/hide-disabled).
  setDisabled: (id: number, disabled: boolean) =>
    fetch(`${SHANKPIT_CHECKPOINTS_ADMIN_BASE}/${id}/disable`, {
      method: 'PATCH',
      credentials: 'include',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ disabled }),
    }).then(async (res) => {
      if (!res.ok) throw new Error(`${res.status}: ${await res.text().catch(() => res.statusText)}`)
      return (await res.json()) as ShankpitCheckpoint
    }),
}

// --- DEADWEIGHT RL checkpoint registry (game-scoped, S503-06/12) ---
// Same shape as the SHANKPIT registry above; served by the generic /api/v1/game-checkpoints/{game} router.
export type DeadweightCheckpoint = ShankpitCheckpoint

// One client per game-scoped registry (/api/v1/game-checkpoints/{game}, admin writes under /admin/nock/api/game-checkpoints/{game}).
// has_weights: the checkpoint carries a native-inference blob (D2: what the live bots pack with).
export type GameCheckpoint = DeadweightCheckpoint & { has_weights?: boolean }

export function gameCheckpoints(game: string) {
  const base = `/api/v1/game-checkpoints/${game}`
  const adminBase = `/admin/nock/api/game-checkpoints/${game}`
  const req = async <T,>(path: string): Promise<T> => {
    const res = await fetch(`${base}${path}`, { credentials: 'include' })
    if (!res.ok) throw new Error(`${res.status}: ${await res.text().catch(() => res.statusText)}`)
    return (await res.json()) as T
  }
  const patch = (path: string, body?: unknown) =>
    fetch(`${adminBase}${path}`, {
      method: 'PATCH',
      credentials: 'include',
      ...(body === undefined ? {} : { headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) }),
    }).then(async (res) => {
      if (!res.ok) throw new Error(`${res.status}: ${await res.text().catch(() => res.statusText)}`)
      return (await res.json()) as GameCheckpoint
    })
  return {
    list: (role?: string) => req<GameCheckpoint[]>(role ? `?role=${enc(role)}` : ''),
    getActive: () => req<GameCheckpoint | null>('/active'),
    activate: (id: number) => patch(`/${id}/activate`),
    setDisabled: (id: number, disabled: boolean) => patch(`/${id}/disable`, { disabled }),
  }
}
export type GameCheckpointsApi = ReturnType<typeof gameCheckpoints>

export const deadweightCheckpoints = gameCheckpoints('deadweight')
export const d2Checkpoints = gameCheckpoints('d2')
export const gfdCheckpoints = gameCheckpoints('gfd')

// ---------------------------------------------------------------------------------------------
// Video editor (founder real-time, 2026-09-27: "blue ocean we need a nock video editor that can
// take uploads from any phone via nock"). Mirrors internal/nock/video_store.go's JSON shapes and
// handlers/nock_videos.go's routes exactly.
// ---------------------------------------------------------------------------------------------

export interface NockVideo {
  id: number
  name: string
  original_filename: string
  size_bytes: number
  duration_ms: number
  width: number
  height: number
  video_codec: string
  has_audio: boolean
  fps: number
  proxy_status: 'pending' | 'ready' | 'failed'
  proxy_error?: string
  source: 'admin' | 'phone'
  upload_link_id?: number
  uploaded_by?: string
  created_at: string
  has_thumb: boolean
}

export interface VideoUploadLink {
  id: number
  token: string
  label: string
  created_by?: string
  expires_at: string
  max_uploads: number
  upload_count: number
  revoked: boolean
  created_at: string
  upload_url: string
  active: boolean
}

export interface VideoSegment {
  clip_id: number
  in_ms: number
  out_ms: number
  /** Crossfade duration blending in from the PREVIOUS segment, ms. 0/undefined = hard cut.
   * Meaningless on segment 0 (no previous segment) -- ignored there. Computed by
   * PARENA/stdlib/video/nle.prn's xfade-out-gain/xfade-in-gain (video/nleEngine.ts), both in the
   * live client-side preview (video/TimelinePreview.tsx) and the server-side ffmpeg render. */
  transition_ms?: number
  /** This clip's own fade-in/fade-out (to/from black + silence), independent of any adjacent
   * transition -- e.g. a documentary clip that should fade up even with no crossfade partner.
   * Computed by nle.prn's fade-envelope. */
  fade_in_ms?: number
  fade_out_ms?: number
}

export interface VideoEDL {
  width: number
  height: number
  fps: number
  segments: VideoSegment[]
}

export interface VideoTimeline {
  id: number
  name: string
  edl: VideoEDL
  render_status: 'none' | 'rendering' | 'ready' | 'failed' | 'stale'
  render_error?: string
  rendered_at?: string
  created_at: string
  updated_at: string
}

// ---- Robot registry (GOLDEN BAND datasheet robot rigs, 2026-09-27) ----
// See IDUNA internal/nock/robot_store.go and GOLDENBAND format/GROBOT_FORMAT.md.

export interface RobotJoint {
  name: string
  child_link: string
  parent: number
  continuous: boolean
  origin_xyz: [number, number, number]
  axis: [number, number, number]
  lower: number
  upper: number
  velocity: number // rad/s, datasheet max joint speed
  effort: number // N*m, datasheet max joint torque
  damping: number
  mass: number // kg, child link
  com: [number, number, number]
  principal_moments: [number, number, number]
}

export interface Robot {
  id: number
  name: string
  manufacturer: string
  model: string
  joint_count: number
  moving_mass_kg: number
  spec_hash: string
  spec_json?: string
  has_skel: boolean
  rig?: { name: string; tcp_joint: number; spec_hash: string; joints: RobotJoint[] }
  source_location?: string
  created_at: string
  updated_at: string
}

// ---- Sounds + shareable filter chains (IDUNA internal/nock/sound_store.go,
// handlers/nock_sounds.go). Founder real-time 2026-09-27: "we need a way to upload and record in
// nock as well as pass filters around". Upload is a raw audio body with metadata in the query.

export interface Sound {
  id: number
  name: string
  mime_type: string
  source: 'upload' | 'record' | 'render'
  duration_ms: number
  sample_rate: number
  channels: number
  size_bytes: number
  content_hash: string
  parent_id?: number
  filter_id?: number
  created_at: string
  updated_at: string
}

const VIDEO_API = '/admin/nock/api'

async function vreq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const res = await fetch(`${VIDEO_API}${path}`, {
    credentials: 'include',
    ...opts,
    headers: opts.body ? { 'Content-Type': 'application/json' } : undefined,
  })
  if (!res.ok) {
    let msg = res.statusText
    try {
      msg = ((await res.json()) as { error?: string }).error ?? msg
    } catch {
      /* non-JSON error body */
    }
    throw new Error(msg)
  }
  if (res.status === 204) return undefined as T
  const text = await res.text()
  return (text ? JSON.parse(text) : undefined) as T
}

export const videos = {
  list: () => vreq<NockVideo[]>('/videos'),
  rename: (id: number, name: string) => vreq<NockVideo>(`/videos/${id}`, { method: 'PATCH', body: JSON.stringify({ name }) }),
  delete: (id: number) => vreq<void>(`/videos/${id}`, { method: 'DELETE' }),
  reproxy: (id: number) => vreq<void>(`/videos/${id}/reproxy`, { method: 'POST' }),
  proxyUrl: (id: number) => `${VIDEO_API}/videos/${id}/proxy`,
  originalUrl: (id: number, download = false) => `${VIDEO_API}/videos/${id}/original${download ? '?download=1' : ''}`,
  thumbUrl: (id: number) => `${VIDEO_API}/videos/${id}/thumb`,

  /** XHR (not fetch) so the UI gets real upload progress for multi-hundred-MB files. */
  upload: (file: File, onProgress: (pct: number) => void) =>
    new Promise<NockVideo>((resolve, reject) => {
      const fd = new FormData()
      fd.append('file', file, file.name)
      const x = new XMLHttpRequest()
      x.open('POST', `${VIDEO_API}/videos`)
      x.withCredentials = true
      x.upload.onprogress = (e) => e.lengthComputable && onProgress(Math.round((e.loaded / e.total) * 100))
      x.onload = () => {
        if (x.status === 201) resolve(JSON.parse(x.responseText) as NockVideo)
        else {
          let msg = `${x.status}`
          try {
            msg = (JSON.parse(x.responseText) as { error?: string }).error ?? msg
          } catch {
            /* keep status */
          }
          reject(new Error(msg))
        }
      }
      x.onerror = () => reject(new Error('network error'))
      x.send(fd)
    }),

  links: () => vreq<VideoUploadLink[]>('/video-upload-links'),
  createLink: (label: string, ttl_minutes: number, max_uploads: number) =>
    vreq<VideoUploadLink>('/video-upload-links', { method: 'POST', body: JSON.stringify({ label, ttl_minutes, max_uploads }) }),
  revokeLink: (id: number) => vreq<void>(`/video-upload-links/${id}`, { method: 'DELETE' }),
  linkQrUrl: (id: number) => `${VIDEO_API}/video-upload-links/${id}/qr`,

  timelines: () => vreq<VideoTimeline[]>('/video-timelines'),
  createTimeline: (name: string, edl?: VideoEDL) =>
    vreq<VideoTimeline>('/video-timelines', { method: 'POST', body: JSON.stringify({ name, edl }) }),
  saveTimeline: (id: number, edl: VideoEDL, name = '') =>
    vreq<VideoTimeline>(`/video-timelines/${id}`, { method: 'PUT', body: JSON.stringify({ name, edl }) }),
  deleteTimeline: (id: number) => vreq<void>(`/video-timelines/${id}`, { method: 'DELETE' }),
  render: (id: number) => vreq<VideoTimeline>(`/video-timelines/${id}/render`, { method: 'POST' }),
  outputUrl: (id: number, download = false, bust = '') =>
    `${VIDEO_API}/video-timelines/${id}/output${download ? '?download=1' : bust ? `?v=${enc(bust)}` : ''}`,
}

export interface SoundFilter {
  id: number
  name: string
  description: string
  chain: import('./sound/chain.ts').Chain
  created_at: string
  updated_at: string
}

export interface SoundUploadMeta {
  source: Sound['source']
  duration_ms?: number
  sample_rate?: number
  channels?: number
  parent_id?: number
  filter_id?: number
}

export const sounds = {
  list: () => req<Sound[]>('/sounds'),
  audioUrl: (id: number) => `${API_BASE}/sounds/${id}/audio`,
  rename: (id: number, name: string) => req<Sound>(`/sounds/${id}`, { method: 'PATCH', body: JSON.stringify({ name }) }),
  delete: (id: number) => req<void>(`/sounds/${id}`, { method: 'DELETE' }),
  upload: (name: string, blob: Blob, meta: SoundUploadMeta) => {
    const q = new URLSearchParams({ name, source: meta.source })
    for (const k of ['duration_ms', 'sample_rate', 'channels', 'parent_id', 'filter_id'] as const) {
      const v = meta[k]
      if (v !== undefined) q.set(k, String(Math.round(v)))
    }
    return req<Sound>(`/sounds?${q}`, { method: 'POST', body: blob, headers: { 'Content-Type': blob.type || 'audio/wav' } })
  },
}

export const soundFilters = {
  list: () => req<SoundFilter[]>('/sound-filters'),
  create: (name: string, description: string, chain: SoundFilter['chain']) =>
    req<SoundFilter>('/sound-filters', { method: 'POST', body: JSON.stringify({ name, description, chain }) }),
  update: (id: number, patch: Partial<Pick<SoundFilter, 'name' | 'description' | 'chain'>>) =>
    req<SoundFilter>(`/sound-filters/${id}`, { method: 'PATCH', body: JSON.stringify(patch) }),
  clone: (id: number, name: string) =>
    req<SoundFilter>(`/sound-filters/${id}/clone`, { method: 'POST', body: JSON.stringify({ name }) }),
  delete: (id: number) => req<void>(`/sound-filters/${id}`, { method: 'DELETE' }),
  /** The public, login-free URL an engine (SHANKPIT) fetches this chain from. */
  publicUrl: (name: string) => `${window.location.origin}/api/v1/nock-sound-filters/${encodeURIComponent(name)}`,
}

export interface RobotSyncReport {
  dir: string
  revision?: string
  items: { name: string; action: 'created' | 'updated' | 'unchanged' | 'skipped' | 'error'; detail?: string }[]
  not_in_git?: string[]
}

const ROBOTS_BASE = '/admin/nock/api/robots'

async function robreq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const res = await fetch(`${ROBOTS_BASE}${path}`, { credentials: 'include', ...opts })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  return (await res.json()) as T
}

export const robots = {
  list: () => robreq<Robot[]>(''),
  get: (id: number) => robreq<Robot>(`/${id}`),
  upload: (spec: File, grobot: File, gskel: File | null) => {
    const fd = new FormData()
    fd.append('spec', spec)
    fd.append('grobot', grobot)
    if (gskel) fd.append('gskel', gskel)
    fd.append('source_location', 'NOCK upload')
    return robreq<Robot>('', { method: 'POST', body: fd })
  },
  delete: (id: number) => robreq<{ deleted: number }>(`/${id}`, { method: 'DELETE' }),
  syncFromGit: () => robreq<RobotSyncReport>('/sync', { method: 'POST' }),
  downloadUrl: (id: number, kind: 'spec' | 'grobot' | 'gskel') => `${ROBOTS_BASE}/${id}/${kind}`,
}

// ---- QR code registry (kanban #459: texture generator + QR generator unified in one NOCK
// "Generators" tab). Same backend the standalone /admin/qr page uses
// (IDUNA/internal/http/handlers/qr.go); NOCK is the full-capability surface. ----
const QR_BASE = '/admin/qr/api/codes'

export interface QrCode {
  id: number
  slug: string
  target_url: string
  label: string
  hit_count: number
  created_by: string
  redirect_url: string
  image_url: string
  created_at: string
  updated_at: string
}

async function qreq<T>(path: string, opts: RequestInit = {}): Promise<T> {
  const headers: Record<string, string> = opts.body ? { 'Content-Type': 'application/json' } : {}
  const res = await fetch(`${QR_BASE}${path}`, { credentials: 'include', ...opts, headers })
  if (!res.ok) {
    const text = await res.text().catch(() => res.statusText)
    throw new Error(`${res.status}: ${text}`)
  }
  if (res.status === 204) return undefined as T
  return (await res.json()) as T
}

export const qrCodes = {
  list: async () => {
    const r = await qreq<QrCode[] | { codes: QrCode[] }>('')
    return Array.isArray(r) ? r : r.codes ?? []
  },
  create: (slug: string, targetUrl: string, label: string) =>
    qreq<QrCode>('', { method: 'POST', body: JSON.stringify({ slug, target_url: targetUrl, label }) }),
  retarget: (slug: string, targetUrl: string, label: string) =>
    qreq<QrCode>(`/${encodeURIComponent(slug)}`, { method: 'PATCH', body: JSON.stringify({ target_url: targetUrl, label }) }),
  delete: (slug: string) => qreq<void>(`/${encodeURIComponent(slug)}`, { method: 'DELETE' }),
  imageUrl: (slug: string) => `${QR_BASE}/${encodeURIComponent(slug)}/image.png?_=${Date.now()}`,
}
