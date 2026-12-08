package executor

import "ota-platform/pkg/gsm0348"

func parseCertificationMode(mode string) gsm0348.CertificationMode {
	switch mode {
	case "NO_SECURITY", "NONE":
		return gsm0348.CertNone
	case "RC":
		return gsm0348.CertRC
	case "CC":
		return gsm0348.CertCC
	case "DS":
		return gsm0348.CertDS
	default:
		return gsm0348.CertNone
	}
}

func parseCounterMode(mode string) gsm0348.CounterMode {
	switch mode {
	case "NO_COUNTER", "NONE":
		return gsm0348.CounterNone
	case "COUNTER_NO_REPLAY", "COUNTER_NO_REPLAY_OR_CHECK":
		return gsm0348.CounterNoReplay
	case "COUNTER_REPLAY_OR_CHECK", "COUNTER_MUST_BE_HIGHER":
		return gsm0348.CounterReplayCheck
	case "COUNTER_MUST_BE_ONE_HIGHER":
		return gsm0348.CounterStrict
	default:
		return gsm0348.CounterNone
	}
}

func parsePoRMode(mode string) gsm0348.PoRMode {
	switch mode {
	case "NO_REPLY", "NONE":
		return gsm0348.PoRNone
	case "REPLY_ALWAYS":
		return gsm0348.PoRAlways
	case "REPLY_ON_ERROR":
		return gsm0348.PoROnError
	default:
		return gsm0348.PoRNone
	}
}

func parseCipherMode(mode string) gsm0348.CipherMode {
	switch mode {
	case "DES_CBC":
		return gsm0348.CipherDES_CBC
	case "TRIPLE_DES_CBC_2_KEYS":
		return gsm0348.Cipher3DES_CBC_2Keys
	case "TRIPLE_DES_CBC_3_KEYS":
		return gsm0348.Cipher3DES_CBC_3Keys
	case "AES_CBC", "AES_CMAC":
		return gsm0348.CipherAES_CBC
	default:
		return gsm0348.CipherDES_CBC
	}
}

func parseAlgo(algo string) byte {
	switch algo {
	case "DES":
		return gsm0348.AlgoDES
	case "AES":
		return gsm0348.AlgoAES
	default:
		return gsm0348.AlgoDES
	}
}

// parsePoRProtocol maps the application's PoR transport to SPI2 b6.
func parsePoRProtocol(protocol string) byte {
	if protocol == "SMS_DELIVER_REPORT" {
		return gsm0348.PoRViaDeliverReport
	}
	return gsm0348.PoRViaSubmit
}

func porStatusDescription(code byte) string {
	switch code {
	case gsm0348.RespOK:
		return "accepted by the card"
	case gsm0348.RespRCCCDSFailed:
		return "RC/CC/DS verification failed"
	case gsm0348.RespCNTRLow:
		return "counter too low"
	case gsm0348.RespCNTRHigh:
		return "counter too high"
	case gsm0348.RespCNTRBlocked:
		return "counter blocked"
	case gsm0348.RespCipheringError:
		return "ciphering error"
	case gsm0348.RespUnidentifiedSecurityError:
		return "unidentified security error"
	case gsm0348.RespInsufficientMemory:
		return "insufficient memory"
	case gsm0348.RespMoreTime:
		return "more time needed, the response follows later"
	case gsm0348.RespTARUnknown:
		return "TAR unknown"
	case gsm0348.RespInsufficientSecurityLevel:
		return "insufficient security level"
	case gsm0348.RespActualResponseSMSSubmit:
		return "the response follows in an SMS-SUBMIT"
	case gsm0348.RespActualResponseUSSD:
		return "the response follows by USSD"
	default:
		return "unknown status"
	}
}
