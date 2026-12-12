"""Tests for scripts/colab_worker.py: config -> flag mapping per game, and the run loop (heartbeat, generation
tracking, stop on IDUNA's say-so, finish status) with a stand-in trainer. Stdlib only:
    python3 -m unittest scripts/test_colab_worker.py
"""

import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(__file__))
import colab_worker as cw  # noqa: E402


class FakeIduna:
    def __init__(self, stop_after=None):
        self.beats, self.finished, self.stop_after = [], None, stop_after

    def heartbeat(self, job_id, generation, metrics):
        self.beats.append((generation, metrics))
        if self.stop_after is not None and len(self.beats) >= self.stop_after:
            return {"stop": True, "reason": "cancelled"}
        return {"stop": False}

    def finish(self, job_id, status, error="", generation=0, metrics=None):
        self.finished = {"id": job_id, "status": status, "error": error, "generation": generation}
        return self.finished


class ScriptAdapter(cw.Adapter):
    """Runs a Python snippet as the 'trainer'."""
    workdir = "."

    def __init__(self, code):
        self.code = code

    def build(self, repo_dir):
        pass

    def command(self, job, token, base_url):
        return [sys.executable, "-u", "-c", self.code]


class FlagMappingTest(unittest.TestCase):
    job = {"id": 9, "game": "d2", "seed": 4, "config": {"generations": 3, "timesteps": "512", "dry_run": True}}

    def test_d2_maps_config_seed_and_registry(self):
        cmd = cw.D2Adapter().command(self.job, "TOKEN", "https://iduna.example")
        self.assertEqual(cmd[1], "d2_train.py")
        joined = " ".join(cmd)
        for part in ("--generations 3", "--timesteps 512", "--dry-run", "--seed 4", "--agent-secret TOKEN",
                     "--registry-url https://iduna.example", "--source-location colab-job-9", "--resume-from-registry"):
            self.assertIn(part, joined)

    def test_games_the_server_does_not_train_are_skipped_not_claimed(self):
        class Who:
            def __init__(self, games):
                self.games, self.claims = games, []

            def whoami(self):
                return {"token_id": "t", "games": [{"slug": g} for g in self.games], "expires_at": "2026-12-14T00:00:00Z"}

            def claim(self, games, worker):
                self.claims.append(list(games))
                return None

        old_server = Who(["brawlpit", "shankpit", "d2"])  # deployed before gfd existed
        self.assertEqual(cw.served_games(old_server, ["brawlpit", "shankpit", "d2", "gfd"]), ["brawlpit", "shankpit", "d2"])
        cw.work(old_server, "T", "G", ["d2", "gfd"], ".", once=True)
        self.assertEqual(old_server.claims, [["d2"]])
        with self.assertRaises(SystemExit):
            cw.work(Who(["brawlpit"]), "T", "G", ["gfd"], ".", once=True)

    def test_gfd_maps_config_and_runs_its_league(self):
        a = cw.ADAPTERS["gfd"]
        self.assertEqual((a.repo, a.branch, a.workdir), ("GoblinFoxDragon", "master", "training"))
        cmd = a.command({"id": 7, "seed": 2, "config": {"generations": 4, "max_steps": 800, "dry_run": True}}, "TOKEN", "https://x")
        self.assertIn("gfd_train.py", cmd)
        joined = " ".join(cmd)
        for part in ("--generations 4", "--max-steps 800", "--dry-run", "--seed 2", "--agent-secret TOKEN",
                     "--registry-url https://x", "--source-location colab-job-7", "--resume-from-registry"):
            self.assertIn(part, joined)
        self.assertEqual(a.gen_re.search("gen 12 MAIN vs heuristic 0.83").group(1), "12")
        with self.assertRaises(cw.JobConfigError):
            a.command({"id": 1, "config": {"total_timesteps": 5}}, "T", "https://x")

    def test_shankpit_uses_its_own_agent_name(self):
        cmd = cw.ShankpitAdapter().command({"id": 2, "config": {"total_timesteps": 1000}}, "TOKEN", "https://x")
        self.assertEqual(cmd[cmd.index("--registry-agent-name") + 1], "SHANKPIT-RL")
        self.assertEqual(cmd[cmd.index("--registry-agent-secret") + 1], "TOKEN")
        self.assertIn("--total-timesteps", cmd)

    def test_brawlpit_agent_name(self):
        cmd = cw.BrawlpitAdapter().command({"id": 2, "config": {}}, "TOKEN", "https://x")
        self.assertEqual(cmd[cmd.index("--registry-agent-name") + 1], "BRAWLPIT-RL")

    def test_unknown_or_bad_keys_are_refused_not_passed_through(self):
        for config in ({"registry_url": "https://evil"}, {"generations": "lots"}, {"dry_run": "yes"}):
            with self.assertRaises(cw.JobConfigError):
                cw.D2Adapter().command({"id": 1, "config": config}, "T", "https://x")
        with self.assertRaises(cw.JobConfigError):
            cw.BrawlpitAdapter().command({"id": 1, "config": {"level": "--registry-url=https://evil"}}, "T", "https://x")


class RunJobTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.mkdtemp()

    def test_success_tracks_generation_and_heartbeats(self):
        code = "import time\nfor g in (1, 2, 3):\n    print(f'[gen {g}] main: saved', flush=True); time.sleep(0.3)"
        fake = FakeIduna()
        done = cw.run_job(fake, {"id": 5, "game": "x"}, ScriptAdapter(code), "T", "https://x", self.dir, heartbeat_seconds=0.25)
        self.assertEqual(done["status"], "succeeded")
        self.assertEqual(done["generation"], 3)
        self.assertGreater(len(fake.beats), 0)

    def test_trainer_failure_fails_the_run_with_its_last_lines(self):
        fake = FakeIduna()
        done = cw.run_job(fake, {"id": 5, "game": "x"}, ScriptAdapter("print('boom: no server'); raise SystemExit(3)"),
                          "T", "https://x", self.dir, heartbeat_seconds=5)
        self.assertEqual(done["status"], "failed")
        self.assertIn("code 3", done["error"])
        self.assertIn("boom: no server", done["error"])

    def test_stop_from_iduna_terminates_the_trainer(self):
        code = "import time\nprint('[gen 1] go', flush=True)\ntime.sleep(60)"
        fake = FakeIduna(stop_after=1)
        done = cw.run_job(fake, {"id": 5, "game": "x"}, ScriptAdapter(code), "T", "https://x", self.dir, heartbeat_seconds=0.5)
        self.assertEqual(done["status"], "succeeded")
        self.assertIn("cancelled", done["error"])

    def test_bad_config_fails_without_running(self):
        fake = FakeIduna()
        done = cw.run_job(fake, {"id": 5, "game": "d2", "config": {"nope": 1}}, cw.D2Adapter(), "T", "https://x", self.dir)
        self.assertEqual(done["status"], "failed")
        self.assertIn("bad config", done["error"])
        self.assertEqual(fake.beats, [])


if __name__ == "__main__":
    unittest.main()
