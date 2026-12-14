package executor

import (
	"context"
	"fmt"

	"ota-platform/internal/execstate"
	"ota-platform/internal/keystore"
	"ota-platform/internal/pipeline"
)

// Key checks: a key_rotation whose PUT KEY ended without a clear outcome
// (no answer, or an answer that does not confirm the new keys) and a
// key_check campaign send the card a harmless command, first secured with
// the card's pending key set, then with its current one. Nothing about the
// card's keys changes before one of them works:
//
//	new keys work      the pending set becomes the card's key set
//	current keys work  the card keeps its keys; with a pending set it is marked rotation_not_applied
//	neither works      the card is marked needs_attention, its keys stay as they are

// checkKVN is the pending key set a check with the new keys uses: the
// rotation's new set, or any pending set of the card for a key_check.
func (w *CardWorker) checkKVN(ctx context.Context, params *execstate.CampaignParams, cardID string) (byte, bool, error) {
	want := byte(0)
	if params.CampaignType == keyRotationType {
		want = byte(params.ToKVN)
	}
	return w.rotation.PendingKVN(ctx, cardID, want)
}

// stepKeys are the KIc and KID that secure the card's step: the pending set
// kvn for a check with the new keys, else the card's own set. wipe clears
// pending keys after use (the card's own keys stay cached).
func (w *CardWorker) stepKeys(ctx context.Context, cmd *execstate.CampaignCommandCache, cardID string, cardKeys *keystore.CardKeyMaterial, kvn byte) (kic, kid []byte, wipe func(), err error) {
	if cmd.Check == execstate.CheckNew && kvn != cardKeys.KVN {
		kic, kid, err := w.rotation.ProbeKeys(ctx, cardID, kvn)
		if err != nil {
			return nil, nil, func() {}, err
		}
		return kic, kid, func() { clear(kic); clear(kid) }, nil
	}
	kic, kid, err = cardKeys.SCP80()
	return kic, kid, func() {}, err
}

// checkAnswered records the card's answer to a check step: worked says the
// card verified the command with the keys it was secured with (kvn).
func (w *CardWorker) checkAnswered(ctx context.Context, cc *campaignExecutionContext, cmd *execstate.CampaignCommandCache, campaignID, cardID string, state *execstate.CardState, kvn byte, worked bool, errText string, por *pipeline.PoR) error {
	if !worked {
		return w.checkFailed(ctx, cc, cmd, campaignID, cardID, state, errText, por)
	}
	defer w.cardKeyCache.Delete(cardID)
	if cmd.Check == execstate.CheckNew {
		if err := w.rotation.Activate(ctx, cardID, kvn, fmt.Sprintf("the card answered a check secured with key set %02X", kvn)); err != nil {
			return fmt.Errorf("activate the checked keys: %w", err)
		}
		return w.end(ctx, campaignID, cardID, state, "completed", state.CurrentStep, state.RetryCount, state.LastMsgID, "", por)
	}
	want := byte(0)
	if cc.params.CampaignType == keyRotationType {
		want = byte(cc.params.ToKVN)
	}
	_, pending, err := w.rotation.PendingKVN(ctx, cardID, want)
	if err != nil {
		return err
	}
	why := fmt.Sprintf("the card answered a check secured with its key set %02X", kvn)
	if err := w.rotation.KeepCurrent(ctx, cardID, pending, why); err != nil {
		return fmt.Errorf("record the key check: %w", err)
	}
	if pending && cc.params.CampaignType == keyRotationType {
		return w.end(ctx, campaignID, cardID, state, "failed", state.CurrentStep, state.RetryCount, state.LastMsgID,
			fmt.Sprintf("rotation not applied: the card still works with its key set %02X and keeps it", kvn), por)
	}
	return w.end(ctx, campaignID, cardID, state, "completed", state.CurrentStep, state.RetryCount, state.LastMsgID, "", por)
}

// checkFailed moves a card whose check failed to the check with its current
// keys, or, when that was the one, marks it needs_attention.
func (w *CardWorker) checkFailed(ctx context.Context, cc *campaignExecutionContext, cmd *execstate.CampaignCommandCache, campaignID, cardID string, state *execstate.CardState, why string, por *pipeline.PoR) error {
	if cmd.Check == execstate.CheckNew {
		return w.toStep(ctx, campaignID, cardID, state, cmd.Sequence+1, "the check with the new keys failed ("+why+"); checking the current keys")
	}
	what := "the card answered neither with its current keys nor with the new ones"
	if cc.params.CampaignType == keyCheckType {
		what = "the card did not answer a check with its keys"
	}
	if err := w.rotation.NeedsAttention(ctx, cardID, what+": "+why); err != nil {
		return fmt.Errorf("record the key check: %w", err)
	}
	w.cardKeyCache.Delete(cardID)
	step, retry, msg := cmd.Sequence, 0, ""
	if state != nil {
		retry, msg = state.RetryCount, state.LastMsgID
	}
	return w.end(ctx, campaignID, cardID, state, "failed", step, retry, msg,
		"needs attention: "+what+" ("+why+"); its keys were not changed", por)
}

// checkInstead runs a key check where a key_rotation or key_check card would
// otherwise end failed or unknown: after a PUT KEY with an unknown outcome,
// and after a failed check. handled: the card went on (or ended) here.
func (w *CardWorker) checkInstead(ctx context.Context, campaignID, cardID string, prev *execstate.CardState, status string, step int, errText string) (bool, error) {
	if w.rotation == nil {
		return false, nil
	}
	cc, err := w.loadCampaignContext(ctx, campaignID)
	if err != nil || cc.params.CampaignType != keyRotationType && cc.params.CampaignType != keyCheckType {
		return false, nil
	}
	cmd := cc.commandByStep[step]
	if cmd == nil {
		return false, nil
	}
	if cmd.Check == "" {
		// The PUT KEY. A clear failure changed nothing on the card.
		if status != "unknown" {
			return false, nil
		}
		return true, w.toStep(ctx, campaignID, cardID, prev, step+1, errText+"; checking which keys the card has")
	}
	return true, w.checkFailed(ctx, cc, cmd, campaignID, cardID, prev, errText, nil)
}
