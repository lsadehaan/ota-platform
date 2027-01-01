package pipeline

import "sync"

// Outbox knows the messages that were stored as sent and are still in the
// engine: in the queue to the senders, or held by one.
type Outbox struct{ m sync.Map }

// Add notes a message, Done takes it out.
func (o *Outbox) Add(msgID string)  { o.m.Store(msgID, struct{}{}) }
func (o *Outbox) Done(msgID string) { o.m.Delete(msgID) }

// Has says whether the message is still here.
func (o *Outbox) Has(msgID string) bool {
	_, ok := o.m.Load(msgID)
	return ok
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
