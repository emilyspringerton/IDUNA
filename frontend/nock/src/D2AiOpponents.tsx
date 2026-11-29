import { d2Checkpoints } from './api'
import { GameAiOpponents } from './DeadweightAiOpponents'

// D2AiOpponents.tsx -- the D2 league's registry (/api/v1/game-checkpoints/d2): every checkpoint the training league
// (DEADWEIGHT_2/training, service d2-train on the games box) pushes, with its Elo. "Set as opponent" is live: within a minute
// d2-policy-sync fetches that checkpoint's weights and the D2 bots on play.okemily.com pack their ships with it. Clearing the
// active checkpoint (or one without weights) puts the bots back on the pool ships.
export default function D2AiOpponents() {
  return (
    <GameAiOpponents
      api={d2Checkpoints}
      title="D2 AI Opponents"
      storageKey="nock.d2AiOpponents.hideDisabled"
      needsWeights
      intro={<>The D2 training league's checkpoints (3 roles, PFSP, Elo per checkpoint), pushed every 5 generations by the d2-train
        service. <strong>Set as opponent</strong> is live: within a minute every D2 bot on the live server packs its ship with that
        policy. Disable a checkpoint to keep it out of the league's resume/warm-start.</>}
      emptyHint="No checkpoints yet -- the d2-train league pushes its first snapshot after generation 5."
      setTitle="The live D2 bots pack their ships with this policy (synced within a minute)."
    />
  )
}
