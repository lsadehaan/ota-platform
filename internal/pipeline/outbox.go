package pipeline

import "sync"

// Outbox knows the messages that were stored as sent and are still in the
// engine: in the queue to the senders, or held by one.
type Outbox struct {
	mu   sync.Mutex
	msgs map[string]outMsg
	sms  map[string]int // by campaign
}

type outMsg struct {
	campaignID string
	sms        int
}

// NewOutbox creates an empty outbox.
func NewOutbox() *Outbox { return &Outbox{msgs: map[string]outMsg{}, sms: map[string]int{}} }

// Add notes a message of so many SMS, Done takes it out.
func (o *Outbox) Add(msgID, campaignID string, sms int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, ok := o.msgs[msgID]; !ok {
		o.msgs[msgID] = outMsg{campaignID, sms}
		o.sms[campaignID] += sms
	}
}

func (o *Outbox) Done(msgID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	m, ok := o.msgs[msgID]
	if !ok {
		return
	}
	delete(o.msgs, msgID)
	if o.sms[m.campaignID] -= m.sms; o.sms[m.campaignID] == 0 {
		delete(o.sms, m.campaignID)
	}
}

// Has says whether the message is still here.
func (o *Outbox) Has(msgID string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.msgs[msgID]
	return ok
}

// SMS is how many SMS of the campaign are here.
func (o *Outbox) SMS(campaignID string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.sms[campaignID]
}

// SMSPlace is where the SMS of a message are.
type SMSPlace int

const (
	PlaceUnknown     SMSPlace = iota // the SMSC does not know it or cannot say
	PlaceEngine                      // not sent yet
	PlaceSMSCQueue                   // in the SMSC, before the first attempt
	PlaceSMSCRetry                   // in the SMSC: it was tried and waits for the next attempt or the phone
	PlaceNetwork                     // on the way to the phone
	PlaceEnded                       // it has a result, the receipt is on its way
	PlaceNotAnswered                 // the SMSC could not be asked
)

func (p SMSPlace) String() string {
	return [...]string{"not_known", "in_engine", "in_smsc", "waiting_for_phone", "in_network", "ended", "no_answer"}[p]
}
