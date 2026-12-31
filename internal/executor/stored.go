package executor

import (
	"context"
	"encoding/hex"
	"fmt"
	"slices"

	"go.uber.org/zap"

	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
)

// An engine stores a receipt and an answer before it stores what they mean for
// the card. If it dies in between, the engine that takes the card over finds
// them in the message log. It applies them before anything else happens to the
// card: sent again, the command would be refused by a card that has run it.

// applyStored applies them. If that fails, for example because the database does
// not answer, nothing else may happen to the card until it has worked. The caller
// has the card's lock.
func (w *CardWorker) applyStored(ctx context.Context, cardID string) error {
	if w.leases == nil {
		return nil
	}
	answers := w.leases.TakeStored(cardID)
	for i, ev := range answers {
		var err error
		if ev.Type == "card.stored_answer" {
			err = w.handleStoredAnswer(ctx, &ev)
		} else {
			err = w.handleDLR(ctx, &ev)
		}
		if err != nil {
			w.leases.KeepStored(answers[i:])
			w.logger.Error("the stored answer of a card is not applied yet, trying again",
				zap.String("campaign_id", ev.CampaignID), zap.String("card_id", cardID), zap.String("msg_id", ev.MsgID), zap.Error(err))
			return fmt.Errorf("apply the stored answer: %w", err)
		}
		w.logger.Info("applied what an earlier engine had stored of the card's answer",
			zap.String("campaign_id", ev.CampaignID), zap.String("card_id", cardID), zap.String("msg_id", ev.MsgID), zap.String("type", ev.Type))
	}
	return nil
}

// handleStoredAnswer is the end of handleMO for an answer that an earlier
// engine decoded and stored.
func (w *CardWorker) handleStoredAnswer(ctx context.Context, event *pipeline.CardEvent) error {
	state, err := w.coord.GetCardState(ctx, event.CampaignID, event.CardID)
	if err != nil {
		return fmt.Errorf("get card state: %w", err)
	}
	if state == nil || isFinal(state.Status) || state.Counter == 0 ||
		event.MsgID != state.LastMsgID && !slices.Contains(state.MayHaveRun, event.MsgID) {
		return nil
	}
	campaignCtx, err := w.loadCampaignContext(ctx, event.CampaignID)
	if err != nil {
		return fmt.Errorf("load campaign context: %w", err)
	}
	// As in handleMO: an answer that does not repeat the counter counts only
	// while the card waits for the answer to that very message.
	if !isAwaiting(state.Status) || event.MsgID != state.LastMsgID {
		if event.PoR == nil || event.PoR.Counter != hex.EncodeToString(counterBytes(state.Counter)) || campaignCtx.params.CampaignType == "scp81" {
			return nil
		}
	}
	cmd := campaignCtx.commandByStep[state.CurrentStep]
	if cmd == nil {
		return fmt.Errorf("no command found at sequence %d for campaign %s", state.CurrentStep, event.CampaignID)
	}
	var kvn byte
	if cmd.Check != "" {
		cardKeys, err := w.loadCardKeys(ctx, event.CardID)
		if err != nil {
			return fmt.Errorf("get card keys: %w", err)
		}
		kvn = cardKeys.KVN
		if cmd.Check == execstate.CheckNew {
			pending, ok, err := w.checkKVN(ctx, campaignCtx.params, event.CardID)
			if err != nil {
				return err
			}
			if ok {
				kvn = pending
			}
		}
	}
	answer := *event
	if event.PoR != nil && event.PoR.Transport != "deliver_report" {
		answer.MsgID = "" // an SMS from the card does not say which copy it answers
	}
	return w.applyAnswer(ctx, &answer, state, campaignCtx, cmd, kvn, event.PoR, event.ErrorCode)
}
