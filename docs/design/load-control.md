# Sending as fast as the network takes

Status: built. The engine sends SMS to go-smsc, which stores each one, answers at once, and hands them to the
network at the speed the network allows.

## The problem

The engine waited `ENGINE_RESPONSE_TIMEOUT_SEC` (120 s) for a receipt, from the moment it sent. Without a rate cap it
sent several times faster than the network takes. The SMS then waited in go-smsc for longer than 120 s, the cards timed
out while their SMS was still to be sent, and the campaign ended with 86 to 98 % of the cards unknown
([benchmark](../benchmarks/2027-01-01-sms-and-scp81.md)). The same timeout hit cards whose phone was switched off:
go-smsc kept their SMS for a day, and the engine gave up after two minutes.

## Rules

1. The engine never has more SMS waiting for their first delivery attempt in the SMSC than it can hand over in a few
   seconds.
2. The time limit for a receipt does not run while the SMS still waits in the engine or in the SMSC: before its first
   attempt, or for a next one because the phone was not reachable.
3. Phones that are switched off do not slow down a campaign and use up no attempts.
4. The admin's rate cap and a campaign's throttle stay upper limits.
5. If the SMSC does not say how full it is and there is no rate cap, nothing is sent, and the campaign says why.

Not a limit on "SMS without a receipt": with 30 % of the phones switched off it would fill up with them and stop the
campaign. Not refusals by the SMSC (`ESME_RMSGQFUL`): they use up the time a card has for an attempt, and each costs a
round trip and a stored state.

## What the SMSC tells

The engine binds with SMPP 5.0 and uses two of its features. go-smsc's side is described in
[load-signal.md](https://github.com/IDNTEQ/go-smsc/blob/main/docs/load-signal.md).

- **`congestion_state`** in `submit_sm_resp` and `enquire_link_resp`. In go-smsc 90, which SMPP calls nearly congested, means that a
  message accepted now waits 3 seconds for its first attempt. Messages that wait for a switched-off phone do not count.
- **`query_sm`** says where one message is: not tried yet, waiting for its next attempt or its phone (a vendor parameter of
  go-smsc), on its way, or ended.

Another SMSC can send `congestion_state` too. What 90 means there is its own choice, and without the vendor parameter a
message that waits for a phone looks like one on its way.

## What the engine does

**Pace** (`pipeline.SendGate`). The senders, one for each place in the SMPP window, stand between the engine's queues and the
link. Each SMS passes the gate. At 90 or more they wait, and the engine asks with `enquire_link` every 100 ms until the
value is lower. The queues are bounded, so the planner stops handing out cards. After 2 seconds without an SMS the cards wait
too, like those of a link that is down, so that a pause or an abort applies to them at once.

The value counts a message when it is accepted. So the engine sees what its own SMS do within a round trip, and at most one
SMPP window too many goes out per engine. Several engines see the same value and need not know of each other.

SMS that waited leave at the rate cap, not all at once (`Throttle.WaitWire`): their cards had passed the cap long before.
The load is looked at again when an SMS had to wait for its turn. A campaign with a rate of its own gets no new cards
while a second's worth of its messages could not leave (`Throttle.Wait`). So after a hold that much goes faster than its
rate, and with it the cards that were handed out before and are still being prepared, a few hundred at most.

Cards that have begun go before new ones (`EventQueue.Take`). Otherwise the cards of a campaign without a rate would all begin
before the first ones end.

An SMS that waited is not sent if its campaign was aborted, or if its card does not wait for it any more, here or at another
engine.

| The link | The engine |
|---|---|
| reports its load | sends below 90 |
| does not report it, there is a rate cap | sends at the cap |
| does not report it, no rate cap | sends nothing: `no_load_signal`, a warning in the log, `ota_smsc_load_signal` is 0 |
| does not answer | sends nothing once the last value is older than 2 seconds |

**Time limit for a receipt** (`executor.receiptChecks`). When a receipt is overdue, the engine finds out where the SMS is. That
happens beside the work on the card: an answer that comes meanwhile is handled as always, and what the check finds only
counts if the card still waits for the same message.

| Where | What happens |
|---|---|
| in this engine or another one | next look after the time limit |
| in the SMSC before its first attempt | next look after the time limit |
| in the SMSC, waiting for its next attempt or the phone | next look after 2, 4, 8 and then every 15 minutes |
| on its way, or ended | the time limit starts when this is seen first. Then the card times out as before |
| the SMSC does not know it or cannot say | asked once more after 10 seconds, then the card times out as before |
| no answer, no link, or another engine does not answer | the question is asked again after 10 seconds |

Of a long command each SMS without a receipt is asked about; one that waits is enough to wait. At most 16 questions are open at a
time. After 7 days the engine would not recognise a receipt any more, so the card times out then at the latest.

A card whose phone stays off ends with the receipt that go-smsc sends when it gives up (`EXPIRED`, after a day unless
configured otherwise). Until then the campaign is running, and its page says how many cards wait for their phone. Who does
not want to wait aborts the campaign.

Nothing of this is stored. After a restart an overdue card is asked about again; the SMSC's ids are in the message log.

## What is visible

| Metric | Meaning |
|---|---|
| `ota_smsc_load_signal` | 1: the SMSC reports its load, 0: it does not |
| `ota_smsc_congestion_state` | the last value |
| `ota_smsc_held_seconds_total` | time in which SMS waited because the SMSC was full |
| `ota_receipt_checks_total{place}` | overdue receipts by where the SMS was: `in_engine`, `in_smsc`, `waiting_for_phone`, `in_network`, `ended`, `not_known`, `no_answer` |
| `smscgw_account_unsent{account}`, `smscgw_account_congestion_state{account}` | the same from go-smsc's side |

`limited_by` of `GET /smsc/link` and the SMSC page is `smsc_load` or `no_load_signal` while SMS are held back. A running campaign has
`held_by` with the same values and `waiting_for_phone`, a number of cards.

## Proof

100,000 cards without a rate cap, on the same servers as the [benchmark](../benchmarks/2027-01-01-sms-and-scp81.md), before and
with this:

| Ten SMS per card | Before | Now |
|---|---|---|
| Ten commands, each with an answer | 13,320 completed, 86,680 unknown | all completed, 1,110 SMS/s, 111 cards/s, 15.0 minutes |
| One command in ten SMS, one answer | 1,526 completed, 98,474 unknown | all completed, 1,106 SMS/s, 111 cards/s, 15.1 minutes |
| Ten commands, 30 % of the phones switched off | not measured | the 70,000 others completed after 12.5 minutes. The 30,000 waited without using up an attempt, and completed after the phones were switched on |

In none of the runs did a command run twice. The figures of the third run are in the benchmark.
