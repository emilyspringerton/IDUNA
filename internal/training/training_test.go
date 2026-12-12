package training_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"iduna/internal/auth/jwt"
	"iduna/internal/store"
	"iduna/internal/training"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time           { return c.t }
func (c *clock) advance(d time.Duration)  { c.t = c.t.Add(d) }
func newClock() *clock                    { return &clock{t: time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)} }
func mustJSON(t *testing.T, v any) []byte { b, err := json.Marshal(v); must(t, err); return b }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newStore(t *testing.T) (*training.Store, *clock) {
	t.Helper()
	db, err := store.OpenSQLite(":memory:")
	must(t, err)
	t.Cleanup(func() { db.Close() })
	must(t, store.RunSQLiteMigrations(db, "../../migrations/truestore"))
	c := newClock()
	return &training.Store{DB: db, Now: c.now}, c
}

func request(t *testing.T, s *training.Store, game string) *training.Job {
	t.Helper()
	j, err := s.RequestJob(context.Background(), training.JobRequest{Game: game, Config: json.RawMessage(`{"generations":5}`), Seed: 7}, "admin")
	must(t, err)
	return j
}

func TestMintedTokenIsATrainingTokenAndCarriesOnlyTrainingPermissions(t *testing.T) {
	s, _ := newStore(t)
	keys, _ := jwt.GenerateKeys()
	tok, raw, err := s.MintToken(context.Background(), keys, "iduna", "admin-1", "colab run")
	must(t, err)
	if tok.ExpiresAt.Sub(tok.CreatedAt) != 48*time.Hour {
		t.Fatalf("ttl = %s, want 48h", tok.ExpiresAt.Sub(tok.CreatedAt))
	}
	if _, err := jwt.Verify(keys, raw); err == nil {
		t.Fatal("jwt.Verify accepted a training token; every ordinary route would too")
	}
	claims, err := jwt.VerifyTraining(keys, raw)
	must(t, err)
	perms, _ := claims["permissions"].([]any)
	want := map[string]bool{"brawlpit.checkpoints.write": true, "shankpit.checkpoints.write": true, "d2.checkpoints.write": true, "gfd.checkpoints.write": true, "training.jobs.work": true}
	if len(perms) != len(want) {
		t.Fatalf("permissions = %v", perms)
	}
	for _, p := range perms {
		if !want[p.(string)] {
			t.Fatalf("unexpected permission %v", p)
		}
	}
	must(t, s.CheckTrainingToken(context.Background(), claims))
}

func TestTokenRevokeAndExpiryAreCheckedAgainstTheRow(t *testing.T) {
	s, c := newStore(t)
	keys, _ := jwt.GenerateKeys()
	ctx := context.Background()
	_, raw, err := s.MintToken(ctx, keys, "", "admin", "")
	must(t, err)
	claims, _ := jwt.VerifyTraining(keys, raw)

	c.advance(48*time.Hour + time.Second)
	if err := s.CheckTrainingToken(ctx, claims); !errors.Is(err, training.ErrTokenExpired) {
		t.Fatalf("expired token: %v", err)
	}

	c.t = newClock().t
	tok2, raw2, _ := s.MintToken(ctx, keys, "", "admin", "")
	claims2, _ := jwt.VerifyTraining(keys, raw2)
	must(t, s.CheckTrainingToken(ctx, claims2))
	must(t, s.RevokeToken(ctx, tok2.ID, "admin"))
	if err := s.CheckTrainingToken(ctx, claims2); !errors.Is(err, training.ErrTokenRevoked) {
		t.Fatalf("revoked token: %v", err)
	}
	if err := s.RevokeToken(ctx, "nope", "admin"); !errors.Is(err, training.ErrNotFound) {
		t.Fatalf("revoke unknown: %v", err)
	}
}

func TestClaimRunsOneJobPerGameInQueueOrder(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	a := request(t, s, "shankpit")
	b := request(t, s, "shankpit")
	d := request(t, s, "d2")

	got, err := s.Claim(ctx, "tok", "colab-1", nil)
	must(t, err)
	if got == nil || got.ID != a.ID || got.Status != training.StatusRunning || got.Worker != "colab-1" {
		t.Fatalf("first claim = %+v, want job %d running", got, a.ID)
	}
	// shankpit is busy, so the next claim skips b and takes d2.
	got, err = s.Claim(ctx, "tok", "colab-2", nil)
	must(t, err)
	if got == nil || got.ID != d.ID {
		t.Fatalf("second claim = %+v, want d2 job %d", got, d.ID)
	}
	got, err = s.Claim(ctx, "tok", "colab-3", nil)
	must(t, err)
	if got != nil {
		t.Fatalf("third claim = job %d; shankpit already has a running job", got.ID)
	}
	// Finishing a frees shankpit for b.
	_, err = s.Finish(ctx, a.ID, "tok", training.StatusSucceeded, "", 5, nil)
	must(t, err)
	got, err = s.Claim(ctx, "tok", "colab-3", []string{"shankpit"})
	must(t, err)
	if got == nil || got.ID != b.ID {
		t.Fatalf("claim after finish = %+v, want %d", got, b.ID)
	}
	if _, err := s.Claim(ctx, "tok", "x", []string{"minecraft"}); !errors.Is(err, training.ErrUnknownGame) {
		t.Fatalf("unknown game claim: %v", err)
	}
}

func TestStaleHeartbeatFailsTheJobAndFreesTheGame(t *testing.T) {
	s, c := newStore(t)
	ctx := context.Background()
	a := request(t, s, "brawlpit")
	b := request(t, s, "brawlpit")
	_, err := s.Claim(ctx, "tok", "colab", nil)
	must(t, err)

	c.advance(10 * time.Minute)
	reply, err := s.Heartbeat(ctx, a.ID, "tok", 3, mustJSON(t, map[string]any{"elo": 1210}))
	must(t, err)
	if reply.Stop || reply.Job.Generation != 3 {
		t.Fatalf("heartbeat reply = %+v", reply)
	}
	c.advance(14 * time.Minute) // within the 15 minute timeout of the last heartbeat
	if j, _ := s.GetJob(ctx, a.ID); j.Status != training.StatusRunning {
		t.Fatalf("status after 14m quiet = %s", j.Status)
	}
	c.advance(2 * time.Minute)
	j, err := s.GetJob(ctx, a.ID)
	must(t, err)
	if j.Status != training.StatusFailed || j.Error == "" {
		t.Fatalf("stale job = %s %q, want failed with a reason", j.Status, j.Error)
	}
	if _, err := s.Heartbeat(ctx, a.ID, "tok", 4, nil); !errors.Is(err, training.ErrNotYourJob) {
		t.Fatalf("heartbeat on a failed job: %v", err)
	}
	got, err := s.Claim(ctx, "tok", "colab-2", nil)
	must(t, err)
	if got == nil || got.ID != b.ID {
		t.Fatalf("claim after stale = %+v, want %d", got, b.ID)
	}
}

func TestGenerationNeverGoesBackwardsAndOnlyTheClaimingTokenReports(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	a := request(t, s, "d2")
	_, _ = s.Claim(ctx, "tok-a", "colab", nil)
	_, err := s.Heartbeat(ctx, a.ID, "tok-a", 9, nil)
	must(t, err)
	r, err := s.Heartbeat(ctx, a.ID, "tok-a", 2, nil)
	must(t, err)
	if r.Job.Generation != 9 {
		t.Fatalf("generation = %d, want 9", r.Job.Generation)
	}
	if _, err := s.Heartbeat(ctx, a.ID, "tok-b", 10, nil); !errors.Is(err, training.ErrNotYourJob) {
		t.Fatalf("other token heartbeat: %v", err)
	}
	if _, err := s.Finish(ctx, a.ID, "tok-b", training.StatusSucceeded, "", 0, nil); !errors.Is(err, training.ErrNotYourJob) {
		t.Fatalf("other token finish: %v", err)
	}
	if _, err := s.Heartbeat(ctx, 999, "tok-a", 1, nil); !errors.Is(err, training.ErrNotFound) {
		t.Fatalf("unknown job: %v", err)
	}
}

func TestCancelQueuedIsImmediateAndRunningStopsAtNextHeartbeat(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	run := request(t, s, "shankpit")
	queued := request(t, s, "shankpit")
	_, _ = s.Claim(ctx, "tok", "colab", nil)

	j, err := s.CancelJob(ctx, queued.ID)
	must(t, err)
	if j.Status != training.StatusCancelled {
		t.Fatalf("queued cancel = %s", j.Status)
	}
	j, err = s.CancelJob(ctx, run.ID)
	must(t, err)
	if j.Status != training.StatusRunning || !j.CancelRequested {
		t.Fatalf("running cancel = %s cancel_requested=%v", j.Status, j.CancelRequested)
	}
	reply, err := s.Heartbeat(ctx, run.ID, "tok", 1, nil)
	must(t, err)
	if !reply.Stop || reply.Reason != "cancelled" {
		t.Fatalf("reply = %+v, want stop", reply)
	}
	j, err = s.Finish(ctx, run.ID, "tok", training.StatusSucceeded, "", 1, nil)
	must(t, err)
	if j.Status != training.StatusCancelled {
		t.Fatalf("finished after cancel = %s, want cancelled", j.Status)
	}
}

func TestRuntimeCapTellsTheWorkerToStop(t *testing.T) {
	s, c := newStore(t)
	ctx := context.Background()
	j, err := s.RequestJob(ctx, training.JobRequest{Game: "d2", MaxMinutes: 30}, "admin")
	must(t, err)
	_, _ = s.Claim(ctx, "tok", "colab", nil)
	c.advance(10 * time.Minute)
	r, _ := s.Heartbeat(ctx, j.ID, "tok", 1, nil)
	if r.Stop {
		t.Fatal("stopped before the cap")
	}
	for i := 0; i < 2; i++ {
		c.advance(10 * time.Minute)
		r, err = s.Heartbeat(ctx, j.ID, "tok", 1, nil)
		must(t, err)
	}
	if !r.Stop {
		t.Fatalf("no stop at the 30 minute cap: %+v", r)
	}
}

func TestRevokeFailsTheTokensRunningJob(t *testing.T) {
	s, _ := newStore(t)
	keys, _ := jwt.GenerateKeys()
	ctx := context.Background()
	tok, _, _ := s.MintToken(ctx, keys, "", "admin", "")
	j := request(t, s, "brawlpit")
	_, _ = s.Claim(ctx, tok.ID, "colab", nil)
	must(t, s.RevokeToken(ctx, tok.ID, "admin"))
	got, _ := s.GetJob(ctx, j.ID)
	if got.Status != training.StatusFailed {
		t.Fatalf("job after revoke = %s", got.Status)
	}
}

func TestPushesAreLoggedAgainstTheTokenAndLinkedToItsRunningJob(t *testing.T) {
	s, _ := newStore(t)
	keys, _ := jwt.GenerateKeys()
	ctx := context.Background()
	tok, _, _ := s.MintToken(ctx, keys, "", "admin", "")
	j := request(t, s, "shankpit")
	_, _ = s.Claim(ctx, tok.ID, "colab", nil)

	p, err := s.RecordPush(ctx, tok.ID, "shankpit", 41)
	must(t, err)
	if p.JobID != j.ID {
		t.Fatalf("push job = %d, want %d", p.JobID, j.ID)
	}
	// A push for a game the token is not running is still logged, with no job.
	p2, err := s.RecordPush(ctx, tok.ID, "d2", 7)
	must(t, err)
	if p2.JobID != 0 {
		t.Fatalf("unlinked push job = %d", p2.JobID)
	}
	got, _ := s.GetJob(ctx, j.ID)
	if len(got.Pushes) != 1 || got.Pushes[0].CheckpointID != 41 {
		t.Fatalf("job pushes = %+v", got.Pushes)
	}
	toks, err := s.ListTokens(ctx, 0)
	must(t, err)
	if len(toks) != 1 || toks[0].Pushes != 2 || !toks[0].Active {
		t.Fatalf("tokens = %+v", toks)
	}
}

func TestRequestJobValidates(t *testing.T) {
	s, _ := newStore(t)
	ctx := context.Background()
	if _, err := s.RequestJob(ctx, training.JobRequest{Game: "minecraft"}, "a"); !errors.Is(err, training.ErrUnknownGame) {
		t.Fatalf("unknown game: %v", err)
	}
	if _, err := s.RequestJob(ctx, training.JobRequest{Game: "d2", Config: json.RawMessage(`[1,2]`)}, "a"); !errors.Is(err, training.ErrBadRequest) {
		t.Fatalf("array config: %v", err)
	}
	if _, err := s.RequestJob(ctx, training.JobRequest{Game: "d2", MaxMinutes: -1}, "a"); !errors.Is(err, training.ErrBadRequest) {
		t.Fatalf("negative cap: %v", err)
	}
	j, err := s.RequestJob(ctx, training.JobRequest{Game: "d2"}, "a")
	must(t, err)
	if string(j.Config) != "{}" || j.Status != training.StatusQueued {
		t.Fatalf("default job = %+v", j)
	}
}
