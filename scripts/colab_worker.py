#!/usr/bin/env python3
"""
scripts/colab_worker.py -- the one Colab cell that works IDUNA's AI training queue (SHANKPIT Dec 9 plan, section 13).

Paste this whole file into one Colab cell and run it. It asks for:
  * the training token (NOCK -> AI -> Training -> "Mint training token"; 48 hours, every training game), and
  * a GitHub token with repo read scope, because the game repos are private and must be cloned.

Then it loops: claim the oldest queued run from IDUNA (POST /api/v1/training/worker/claim), clone or update
that game's repo, build it with the game's own Colab build steps, and run the game's own three-role league
trainer with the run's config, while reporting heartbeat, generation and the trainer's last lines every
minute. When the trainer exits the run is finished as succeeded or failed. A cancel from NOCK, or the run's
runtime cap, arrives on a heartbeat: the trainer is stopped and the run finished. Colab cannot accept
connections, so the worker always pulls; IDUNA never calls it.

The trainers are not changed for this. Each still logs in with POST /api/v1/auth/agent, and IDUNA answers a
training token given as the agent secret with the same token, so the token is the trainer's registry
credential too. Every checkpoint it pushes is logged against the token and linked to this run. Every run
passes --resume-from-registry, so a run on a fresh Colab runtime continues the game's league instead of
starting over -- which is also the recovery when a free Colab session disconnects (IDUNA fails the run after
15 minutes without a heartbeat; request it again and start a new cell).

Adapters (one per game, ADAPTERS below) map a run's config onto that game's trainer flags. Only the listed
keys are accepted; an unknown key fails the run instead of being passed through as a flag.

  brawlpit  BRAWLPIT/scripts/rl_train_packet.py   total_timesteps, save_freq, num_envs, ent_coef, device, level
  shankpit  SHANKPIT/scripts/rl_train_packet.py   total_timesteps, save_freq, max_episode_steps, heuristic_opponents
  d2        DEADWEIGHT_2/training/d2_train.py     generations, timesteps, save_freq, episodes, ent_coef, dry_run (+ seed)
  gfd       GoblinFoxDragon/training/gfd_train.py generations, timesteps, save_freq, episodes, eval_episodes, max_steps, ent_coef,
                                                  dry_run (+ seed); the build installs Go when the runtime has none

Environment overrides: IDUNA_BASE_URL (default https://okemily.com), IDUNA_TRAINING_TOKEN, GITHUB_TOKEN,
TRAINING_GAMES (comma list; default all), TRAINING_WORK_DIR (default /content or the current directory),
TRAINING_POLL_SECONDS (default 30), TRAINING_ONCE=1 (work one run, then exit).

Before the first Colab run pushes D2 checkpoints, stop the d2-train service on the games box: only one
trainer may push to a game's registry at a time.
"""

import getpass
import json
import os
import re
import socket
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from collections import deque

IDUNA_BASE_URL = os.environ.get("IDUNA_BASE_URL", "https://okemily.com").rstrip("/")
HEARTBEAT_SECONDS = int(os.environ.get("TRAINING_HEARTBEAT_SECONDS", "60"))
POLL_SECONDS = int(os.environ.get("TRAINING_POLL_SECONDS", "30"))
USER_AGENT = "iduna-colab-worker/1 (+IDUNA/scripts/colab_worker.py)"  # Cloudflare refuses urllib's default UA


class JobConfigError(ValueError):
    """The run's config cannot be mapped onto the trainer's flags."""


# --- IDUNA client ---------------------------------------------------------------------------------------------

class Iduna:
    def __init__(self, base_url, token):
        self.base_url = base_url.rstrip("/")
        self.token = token

    def _post(self, path, body):
        return self._call(path, "POST", json.dumps(body).encode())

    def _call(self, path, method, data=None):
        req = urllib.request.Request(
            self.base_url + path, data=data, method=method,
            headers={"Content-Type": "application/json", "Authorization": "Bearer " + self.token, "User-Agent": USER_AGENT})
        try:
            with urllib.request.urlopen(req, timeout=30) as resp:
                if resp.status == 204:
                    return None
                return json.loads(resp.read().decode() or "null")
        except urllib.error.HTTPError as e:
            detail = e.read().decode(errors="replace")[:300]
            raise RuntimeError(f"IDUNA {path}: HTTP {e.code}: {detail}") from None

    def whoami(self):
        """The token's id and expiry, and the games this IDUNA trains."""
        return self._call("/api/v1/training/worker/whoami", "GET")

    def claim(self, games, worker):
        return self._post("/api/v1/training/worker/claim", {"games": games, "worker": worker})

    def heartbeat(self, job_id, generation, metrics):
        return self._post(f"/api/v1/training/worker/jobs/{job_id}/heartbeat", {"generation": generation, "metrics": metrics})

    def finish(self, job_id, status, error="", generation=0, metrics=None):
        return self._post(f"/api/v1/training/worker/jobs/{job_id}/finish",
                          {"status": status, "error": error, "generation": generation, "metrics": metrics or {}})


# --- adapters -------------------------------------------------------------------------------------------------

def _run(cmd, cwd=None):
    print("$ " + " ".join(cmd), flush=True)
    subprocess.run(cmd, cwd=cwd, check=True)


def _flags(config, allowed):
    """Map config keys onto --flags. allowed: key -> (flag, type). bool True adds the bare flag."""
    unknown = sorted(set(config) - set(allowed))
    if unknown:
        raise JobConfigError(f"unknown config key(s) {unknown}; this game accepts {sorted(allowed)}")
    out = []
    for key in sorted(config):
        flag, kind = allowed[key]
        value = config[key]
        if kind is bool:
            if not isinstance(value, bool):
                raise JobConfigError(f"{key} must be true or false")
            if value:
                out.append(flag)
            continue
        try:
            value = kind(value)
        except (TypeError, ValueError):
            raise JobConfigError(f"{key} must be {kind.__name__}, got {value!r}") from None
        if kind is str and (not value or value.startswith("-")):
            raise JobConfigError(f"{key} must be a plain value")
        out += [flag, str(value)]
    return out


def _import_colab_train(repo_dir):
    """The game's own scripts/colab_train.py holds its tested Colab build steps (_bootstrap_build); reuse them."""
    sys.path.insert(0, os.path.join(repo_dir, "scripts"))
    try:
        import importlib
        if "colab_train" in sys.modules:
            del sys.modules["colab_train"]
        return importlib.import_module("colab_train")
    finally:
        sys.path.pop(0)


class Adapter:
    repo = ""
    branch = "main"
    workdir = "."            # where the trainer runs, relative to the repo
    gen_re = re.compile(r"\[gen (\d+)\]")

    def build(self, repo_dir):
        raise NotImplementedError

    def command(self, job, token, base_url):
        raise NotImplementedError


class BrawlpitAdapter(Adapter):
    repo, branch = "BRAWLPIT", "main"
    allowed = {
        "total_timesteps": ("--total-timesteps", int), "save_freq": ("--save-freq", int), "num_envs": ("--num-envs", int),
        "ent_coef": ("--ent-coef", float), "device": ("--device", str), "level": ("--level", str),
    }

    def build(self, repo_dir):
        cwd = os.getcwd()
        os.chdir(repo_dir)
        try:
            _import_colab_train(repo_dir)._bootstrap_build()
        finally:
            os.chdir(cwd)

    def command(self, job, token, base_url):
        return [sys.executable, "scripts/rl_train_packet.py", *_flags(job.get("config") or {}, self.allowed),
                "--league-dir", "league_data", "--output-dir", f"var/rl_checkpoints/job-{job['id']}",
                "--registry-url", base_url, "--registry-agent-name", "BRAWLPIT-RL", "--registry-agent-secret", token,
                "--registry-source-location", f"colab-job-{job['id']}", "--resume-from-registry"]


class ShankpitAdapter(BrawlpitAdapter):
    repo, branch = "SHANKPIT", "master"
    allowed = {
        "total_timesteps": ("--total-timesteps", int), "save_freq": ("--save-freq", int),
        "max_episode_steps": ("--max-episode-steps", int), "heuristic_opponents": ("--heuristic-opponents", int),
    }

    def command(self, job, token, base_url):
        cmd = super().command(job, token, base_url)
        cmd[cmd.index("--registry-agent-name") + 1] = "SHANKPIT-RL"
        return cmd


class D2Adapter(Adapter):
    repo, branch, workdir = "DEADWEIGHT_2", "main", "training"
    gen_re = re.compile(r"^gen (\d+)\b")
    allowed = {
        "generations": ("--generations", int), "timesteps": ("--timesteps", int), "save_freq": ("--save-freq", int),
        "episodes": ("--episodes", int), "ent_coef": ("--ent-coef", float), "dry_run": ("--dry-run", bool),
    }

    def build(self, repo_dir):
        _run(["apt-get", "-qq", "update"])
        _run(["apt-get", "-qq", "install", "-y", "build-essential", "pkg-config", "libsdl2-dev"])
        _run(["bash", "scripts/build.sh"], cwd=repo_dir)
        _run([sys.executable, "-m", "pip", "install", "-q", "numpy", "gymnasium", "sb3-contrib"])

    def command(self, job, token, base_url):
        return [sys.executable, "d2_train.py", *_flags(job.get("config") or {}, self.allowed),
                "--seed", str(int(job.get("seed") or 0)), "--league-dir", "league_data",
                "--registry-url", base_url, "--agent-secret", token,
                "--source-location", f"colab-job-{job['id']}", "--resume-from-registry"]


def _ensure_go(work_dir):
    """Colab has no Go. Install the current stable release under work_dir (no root needed) and put it on PATH."""
    if subprocess.run(["sh", "-c", "command -v go"], capture_output=True).returncode == 0:
        return
    root = os.path.join(work_dir, "go-toolchain")
    gobin = os.path.join(root, "go", "bin")
    if not os.path.exists(os.path.join(gobin, "go")):
        req = urllib.request.Request("https://go.dev/dl/?mode=json", headers={"User-Agent": USER_AGENT})
        with urllib.request.urlopen(req, timeout=60) as resp:
            version = json.loads(resp.read().decode())[0]["version"]
        os.makedirs(root, exist_ok=True)
        tgz = os.path.join(root, "go.tgz")
        _run(["curl", "-fsSL", "-o", tgz, f"https://go.dev/dl/{version}.linux-amd64.tar.gz"])
        _run(["tar", "-C", root, "-xzf", tgz])
        os.remove(tgz)
    os.environ["PATH"] = gobin + os.pathsep + os.environ.get("PATH", "")


class GfdAdapter(Adapter):
    repo, branch, workdir = "GoblinFoxDragon", "master", "training"
    gen_re = re.compile(r"^gen (\d+)\b")
    allowed = {
        "generations": ("--generations", int), "timesteps": ("--timesteps", int), "save_freq": ("--save-freq", int),
        "episodes": ("--episodes", int), "eval_episodes": ("--eval-episodes", int), "max_steps": ("--max-steps", int),
        "ent_coef": ("--ent-coef", float), "dry_run": ("--dry-run", bool),
    }

    def build(self, repo_dir):
        _ensure_go(os.path.dirname(os.path.abspath(repo_dir)))
        _run(["bash", "training/build.sh"], cwd=repo_dir)
        _run([sys.executable, "-m", "pip", "install", "-q", "numpy", "gymnasium", "sb3-contrib"])

    def command(self, job, token, base_url):
        return [sys.executable, "-u", "gfd_train.py", *_flags(job.get("config") or {}, self.allowed),
                "--seed", str(int(job.get("seed") or 0)), "--league-dir", "league_data",
                "--registry-url", base_url, "--agent-secret", token,
                "--source-location", f"colab-job-{job['id']}", "--resume-from-registry"]


ADAPTERS = {"brawlpit": BrawlpitAdapter(), "shankpit": ShankpitAdapter(), "d2": D2Adapter(), "gfd": GfdAdapter()}


# --- running one job ------------------------------------------------------------------------------------------

def checkout(adapter, github_token, work_dir):
    repo_dir = os.path.join(work_dir, adapter.repo)
    if os.path.isdir(os.path.join(repo_dir, ".git")):
        _run(["git", "-C", repo_dir, "fetch", "-q", "origin", adapter.branch])
        _run(["git", "-C", repo_dir, "reset", "-q", "--hard", "origin/" + adapter.branch])
    else:
        url = f"https://{github_token}@github.com/emilyspringerton/{adapter.repo}.git"
        print(f"$ git clone https://***@github.com/emilyspringerton/{adapter.repo}.git", flush=True)
        subprocess.run(["git", "clone", "-q", "--branch", adapter.branch, url, repo_dir], check=True)
        # don't leave the GitHub token in the clone's remote URL
        subprocess.run(["git", "-C", repo_dir, "remote", "set-url", "origin",
                        f"https://github.com/emilyspringerton/{adapter.repo}.git"], check=True)
    head = subprocess.run(["git", "-C", repo_dir, "log", "--oneline", "-1"], capture_output=True, text=True).stdout.strip()
    return repo_dir, head


def run_job(iduna, job, adapter, token, base_url, repo_dir, commit="", heartbeat_seconds=HEARTBEAT_SECONDS):
    """Run the trainer for job, heartbeating until it exits or IDUNA says stop. Returns the finished job."""
    job_id = job["id"]
    try:
        cmd = adapter.command(job, token, base_url)
    except JobConfigError as e:
        print(f"run {job_id}: bad config: {e}", flush=True)
        return iduna.finish(job_id, "failed", f"bad config: {e}")

    shown = ["***" if c == token else c for c in cmd]
    print(f"run {job_id} ({job['game']}): $ {' '.join(shown)}", flush=True)
    started = time.time()
    proc = subprocess.Popen(cmd, cwd=os.path.join(repo_dir, adapter.workdir), stdout=subprocess.PIPE,
                            stderr=subprocess.STDOUT, text=True, bufsize=1)
    state = {"generation": 0}
    tail = deque(maxlen=20)

    def reader():
        for line in proc.stdout:
            print(line, end="", flush=True)
            line = line.rstrip("\n")
            tail.append(line[:300])
            m = adapter.gen_re.search(line)
            if m:
                state["generation"] = max(state["generation"], int(m.group(1)))

    t = threading.Thread(target=reader, daemon=True)
    t.start()

    def metrics():
        return {"elapsed_s": int(time.time() - started), "commit": commit, "last_lines": list(tail)[-5:]}

    stop_reason = ""
    next_beat = time.time() + heartbeat_seconds
    while proc.poll() is None:
        time.sleep(0.2)
        if time.time() < next_beat:
            continue
        next_beat = time.time() + heartbeat_seconds
        try:
            reply = iduna.heartbeat(job_id, state["generation"], metrics())
        except Exception as e:  # a missed heartbeat is survivable; 15 quiet minutes is not
            print(f"run {job_id}: heartbeat failed: {e}", flush=True)
            continue
        if reply and reply.get("stop"):
            stop_reason = reply.get("reason") or "stop requested"
            print(f"run {job_id}: IDUNA says stop ({stop_reason}); stopping the trainer", flush=True)
            proc.terminate()
            try:
                proc.wait(timeout=30)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
            break
    t.join(timeout=5)
    code = proc.returncode
    if stop_reason:
        # cancelled runs end cancelled on IDUNA's side whatever we send; a cap is a normal end
        return iduna.finish(job_id, "succeeded", f"stopped: {stop_reason}", state["generation"], metrics())
    if code == 0:
        return iduna.finish(job_id, "succeeded", "", state["generation"], metrics())
    return iduna.finish(job_id, "failed", f"trainer exited with code {code}: " + " | ".join(list(tail)[-3:]),
                        state["generation"], metrics())


def served_games(iduna, games):
    """The games in `games` that this IDUNA also trains. A worker can be newer than the IDUNA it works (it knows a game the server
    doesn't have yet); claiming an unknown game is refused outright, so leave those out and say so instead of failing every claim."""
    who = iduna.whoami() or {}
    server = [g["slug"] if isinstance(g, dict) else g for g in who.get("games") or []]
    if who.get("expires_at"):
        print(f"Training token OK, expires {who['expires_at']}.", flush=True)
    skipped = [g for g in games if g not in server]
    if skipped:
        print(f"This IDUNA does not train {', '.join(skipped)} yet; skipping. It trains: {', '.join(server) or 'nothing'}.", flush=True)
    return [g for g in games if g in server]


def work(iduna, token, github_token, games, work_dir, once=False, base_url=IDUNA_BASE_URL, adapters=None):
    adapters = adapters or ADAPTERS
    worker = f"colab@{socket.gethostname()}"
    games = served_games(iduna, games)
    if not games:
        raise SystemExit("Nothing to work: none of this worker's games are trained by this IDUNA.")
    print(f"Working IDUNA's training queue at {base_url} for {', '.join(games)} as {worker}. "
          f"Waiting for a run: request one in NOCK -> AI -> Training (checked every {POLL_SECONDS} s).", flush=True)
    while True:
        job = iduna.claim(games, worker)
        if job is None:
            if once:
                print("No queued run.", flush=True)
                return None
            time.sleep(POLL_SECONDS)
            continue
        adapter = adapters[job["game"]]
        print(f"\nClaimed run {job['id']} ({job['game']}), config {json.dumps(job.get('config'))}", flush=True)
        try:
            repo_dir, commit = checkout(adapter, github_token, work_dir) if adapter.repo else (work_dir, "")
            adapter.build(repo_dir)
        except Exception as e:
            print(f"run {job['id']}: setup failed: {e}", flush=True)
            done = iduna.finish(job["id"], "failed", f"setup failed: {e}"[:1500])
        else:
            done = run_job(iduna, job, adapter, token, base_url, repo_dir, commit)
        print(f"Run {done['id']} finished: {done['status']} at generation {done['generation']}"
              + (f" ({done['error']})" if done.get("error") else ""), flush=True)
        if once:
            return done


def main():
    token = os.environ.get("IDUNA_TRAINING_TOKEN") or getpass.getpass("IDUNA training token (NOCK -> AI -> Training): ")
    github_token = os.environ.get("GITHUB_TOKEN") or getpass.getpass("GitHub token (repo read scope, to clone the game repos): ")
    games = [g.strip() for g in os.environ.get("TRAINING_GAMES", ",".join(ADAPTERS)).split(",") if g.strip()]
    for g in games:
        if g not in ADAPTERS:
            sys.exit(f"unknown game {g!r}; known: {', '.join(ADAPTERS)}")
    work_dir = os.environ.get("TRAINING_WORK_DIR") or ("/content" if os.path.isdir("/content") else os.getcwd())
    work(Iduna(IDUNA_BASE_URL, token.strip()), token.strip(), github_token.strip(), games, work_dir,
         once=os.environ.get("TRAINING_ONCE") == "1")


if __name__ == "__main__":
    main()
