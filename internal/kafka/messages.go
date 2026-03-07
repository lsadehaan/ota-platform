package kafka

import "time"

// SendSMSMessage is produced to the send-sms topic to request sending an OTA SMS.
type SendSMSMessage struct {
	MsgID      string    `json:"msg_id"`
	CampaignID string    `json:"campaign_id"`
	CardID     string    `json:"card_id"`
	MSISDN     string    `json:"msisdn"`
	TON        byte      `json:"ton"`
	NPI        byte      `json:"npi"`
	DataCoding byte      `json:"data_coding"`
	ProtocolID byte      `json:"protocol_id"`
	ESMClass   byte      `json:"esm_class"`
	Parts      []SMSPart `json:"parts"`
}

// SMSPart represents one segment of a concatenated SMS.
type SMSPart struct {
	Sequence int    `json:"sequence"`
	Total    int    `json:"total"`
	RefNum   int    `json:"ref_num"`
	Payload  string `json:"payload"` // hex-encoded binary payload
}

// DLRMessage is produced to the sms-dlr topic when a delivery report is received.
type DLRMessage struct {
	MsgID         string    `json:"msg_id"`
	SMPPMessageID string    `json:"smpp_message_id"`
	Status        string    `json:"status"` // DELIVRD, FAILED, UNDELIV, EXPIRED, DELETED, REJECTD, ACCEPTD
	ErrorCode     int       `json:"error_code"`
	Timestamp     time.Time `json:"timestamp"`
}

// MOMessage is produced to the sms-mo topic when a mobile-originated message is received.
type MOMessage struct {
	SourceMSISDN string    `json:"source_msisdn"`
	DestMSISDN   string    `json:"dest_msisdn"`
	PayloadHex   string    `json:"payload_hex"` // hex-encoded payload
	Timestamp    time.Time `json:"timestamp"`
}
