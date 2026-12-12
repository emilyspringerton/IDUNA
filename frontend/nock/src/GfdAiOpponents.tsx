import { gfdCheckpoints } from './api'
import { GameAiOpponents } from './DeadweightAiOpponents'

// GfdAiOpponents.tsx -- GoblinFoxDragon's league registry (/api/v1/game-checkpoints/gfd): every checkpoint the GFD bot league
// (GoblinFoxDragon/training/gfd_train.py, run as a NOCK -> AI -> Training job on the Colab worker) pushes, with its Elo
// (founder 2026-12-12: "can we get a GFD opponents page ... on nock so we can see the elos"). Honest scope: "Set as opponent"
// marks the registry's active checkpoint; nothing on the live GFD server plays it yet (bots on the duel ladder are the next step).
export default function GfdAiOpponents() {
  return (
    <GameAiOpponents
      api={gfdCheckpoints}
      title="GFD AI Opponents"
      storageKey="nock.gfdAiOpponents.hideDisabled"
      intro={<>The GoblinFoxDragon bot league's checkpoints (3 roles, PFSP, Elo per checkpoint), pushed by each GFD run from
        <strong> AI &rarr; Training</strong>. <strong>Set as opponent</strong> marks the active checkpoint, but no live GFD bot
        plays it yet. Disable a checkpoint to keep it out of the league's resume/warm-start.</>}
      emptyHint="No checkpoints yet -- request a gfd run in AI -> Training; it pushes a snapshot every save_freq generations."
      setTitle="Marks this as the registry's active GFD opponent (not yet played by live bots)."
    />
  )
}
