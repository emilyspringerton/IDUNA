import { gfdCheckpoints } from './api'
import { GameAiOpponents } from './DeadweightAiOpponents'

// GfdAiOpponents.tsx -- GoblinFoxDragon's league registry (/api/v1/game-checkpoints/gfd): every checkpoint the GFD bot league
// (GoblinFoxDragon/training/gfd_train.py, run as a NOCK -> AI -> Training job on the Colab worker) pushes, with its Elo
// (founder 2026-12-12: "can we get a GFD opponents page ... on nock so we can see the elos"). "Set as opponent" is live: within a
// minute the league bots on the live GFD server (GoblinFoxDragon apps2/mud/league_bots.go: MossBot, KestrelBot, BrindleBot) play
// that checkpoint's weights; with none set they play the heuristic farmer. Checkpoints pushed before GoblinFoxDragon@7ff6055 carry
// no weights, so they cannot be set.
export default function GfdAiOpponents() {
  return (
    <GameAiOpponents
      api={gfdCheckpoints}
      title="GFD AI Opponents"
      storageKey="nock.gfdAiOpponents.hideDisabled"
      needsWeights
      intro={<>The GoblinFoxDragon bot league's checkpoints (3 roles, PFSP, Elo per checkpoint), pushed by each GFD run from
        <strong> AI &rarr; Training</strong>. <strong>Set as opponent</strong> is live: within a minute the league bots on the
        GFD server (MossBot, KestrelBot, BrindleBot) play that policy; with none set they play the heuristic farmer. Only checkpoints
        with weights (every run from now on) can be set. Disable a checkpoint to keep it out of the league's resume/warm-start.</>}
      emptyHint="No checkpoints yet -- request a gfd run in AI -> Training; it pushes a snapshot every save_freq generations."
      setTitle="The live GFD league bots play this policy (synced within a minute)."
    />
  )
}
