// Package gsm0348 builds and parses secured packets for remote management of
// UICCs over SMS: ETSI TS 102 225 (secured packet structure) as carried in
// SMS-PP by 3GPP TS 31.115, with TS 102 226 compact remote responses.
package gsm0348

import "context"

// CertificationMode is the RC/CC/DS field of SPI1 (TS 102 225 5.1.1).
type CertificationMode byte

const (
	CertNone CertificationMode = 0x00 // no RC, CC or DS
	CertRC   CertificationMode = 0x01 // redundancy check (CRC-32)
	CertCC   CertificationMode = 0x02 // cryptographic checksum
	CertDS   CertificationMode = 0x03 // digital signature (not implemented)
)

// CounterMode is the counter field of SPI1 (TS 102 225 5.1.1).
type CounterMode byte

const (
	CounterNone        CounterMode = 0x00 // no counter available
	CounterNoReplay    CounterMode = 0x01 // counter available, no replay or sequence checking
	CounterReplayCheck CounterMode = 0x02 // process if counter is higher than the RE value
	CounterStrict      CounterMode = 0x03 // process if counter is one higher than the RE value
)

// PoRMode is the PoR field of SPI2.
type PoRMode byte

const (
	PoRNone    PoRMode = 0x00
	PoRAlways  PoRMode = 0x01
	PoROnError PoRMode = 0x02
)

// PoR transport, SPI2 b6 (TS 31.115 4.2).
const (
	PoRViaDeliverReport byte = 0x00 // PoR in the SMS-DELIVER-REPORT (RP-ACK/RP-ERROR)
	PoRViaSubmit        byte = 0x01 // PoR in a separate SMS-SUBMIT from the UICC
)

// Algorithm values for the b2b1 bits of KIc / KID (TS 102 225 5.1.2, 5.1.3).
const (
	AlgoImplicit byte = 0x00 // known implicitly by both entities (not usable here)
	AlgoDES      byte = 0x01 // DES family; the mode selects DES / 3DES-2 / 3DES-3
	AlgoAES      byte = 0x02 // AES: AES-CBC for KIc, AES-CMAC for KID
)

// CipherMode is the b4b3 mode of a DES-family KIc/KID. For AES the mode bits
// are always 00 (AES-CBC for KIc, AES-CMAC for KID), so the mode is ignored.
type CipherMode byte

const (
	CipherDES_CBC        CipherMode = 0x00
	Cipher3DES_CBC_2Keys CipherMode = 0x01
	Cipher3DES_CBC_3Keys CipherMode = 0x02
	CipherAES_CBC        CipherMode = 0x03 // selects AES when the algorithm is not given explicitly
)

// Response status codes: TS 102 225 5.2 table 5, and TS 31.115 clause 7 for
// the codes reserved for 3GPP.
const (
	RespOK                        = 0x00 // PoR OK
	RespRCCCDSFailed              = 0x01 // RC/CC/DS failed
	RespCNTRLow                   = 0x02 // CNTR low
	RespCNTRHigh                  = 0x03 // CNTR high
	RespCNTRBlocked               = 0x04 // CNTR blocked
	RespCipheringError            = 0x05 // ciphering error
	RespUnidentifiedSecurityError = 0x06 // command header not understood; PoR sent without security
	RespInsufficientMemory        = 0x07 // insufficient memory to process the message
	RespMoreTime                  = 0x08 // more time needed; a later response packet follows
	RespTARUnknown                = 0x09 // TAR unknown
	RespInsufficientSecurityLevel = 0x0A // insufficient security level
	RespActualResponseSMSSubmit   = 0x0B // TS 31.115: the actual response data follows in an SMS-SUBMIT
	RespActualResponseUSSD        = 0x0C // TS 31.115: the actual response data follows by USSD
)

// SecurityProfile holds the security parameters of one TAR (application) on
// a card, as needed to build command packets and parse response packets.
type SecurityProfile struct {
	CertMode    CertificationMode
	Ciphered    bool
	CounterMode CounterMode
	PoRMode     PoRMode
	PoRCertMode CertificationMode
	PoRCiphered bool
	PoRProtocol byte // PoRViaDeliverReport or PoRViaSubmit

	KIcAlgo     byte // AlgoDES or AlgoAES
	KIcMode     CipherMode
	KIcKeysetID byte // 0..15

	KIDAlgo     byte // AlgoDES or AlgoAES
	KIDMode     CipherMode
	KIDKeysetID byte // 0..15
}

// CryptoProvider performs MAC and encryption without exposing raw key
// material (for example an HSM).
//
// ComputeMAC receives the exact RC/CC input defined by TS 102 225 (no
// padding added); the provider applies the algorithm's own padding: zero
// padding to 8 octets for DES/3DES CBC-MAC, none for AES-CMAC. It returns the
// full MAC; the caller truncates it to the CC length.
// Encrypt receives block-aligned data and encrypts it in CBC mode with an
// all-zero IV.
type CryptoProvider interface {
	ComputeMAC(ctx context.Context, cardID string, algo, mode string, data []byte) ([]byte, error)
	Encrypt(ctx context.Context, cardID string, algo, mode string, data []byte) ([]byte, error)
}

// CommandPacketInput provides the variable data for one command packet.
type CommandPacketInput struct {
	TAR          [3]byte
	Counter      [5]byte
	CipheringKey []byte // KIc key; used when CryptoProvider is nil
	SigningKey   []byte // KID key; used when CryptoProvider is nil
	UserData     []byte // secured data, e.g. a TS 102 226 compact command string

	// CryptoProvider, when set, performs MAC and encryption instead of the
	// raw CipheringKey/SigningKey above. CardID identifies the card's keys.
	CryptoProvider CryptoProvider
	CardID         string
}

// ResponsePacket holds a parsed response packet (TS 102 225 5.2).
type ResponsePacket struct {
	TAR        [3]byte
	Counter    [5]byte
	PCNTR      byte
	StatusCode byte
	Signature  []byte
	Data       []byte // additional response data, padding removed

	// Authenticated is true only when the profile asks for a PoR CC and the
	// CC verified with the KID. An RC (integrity only), a PoR without
	// RC/CC/DS and an unsecured error PoR (TS 102 225 4.1: a card that cannot
	// authenticate the command answers without security) are not
	// authenticated.
	Authenticated bool

	// Remote is the decoded TS 102 226 compact remote response, when the
	// status is PoR OK and Data is present.
	Remote *CompactResponse
}
