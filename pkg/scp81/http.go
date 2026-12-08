package scp81

// HTTP header names and values of Amendment B 3.4 and TS 102 226 Annex B.
// Header names are case-insensitive (RFC 9110 5.1); a RAS still emits these
// exact spellings because some agents compare them literally.
const (
	HeaderProtocol       = "X-Admin-Protocol"
	HeaderFrom           = "X-Admin-From"
	HeaderNextURI        = "X-Admin-Next-URI"
	HeaderSCWSNextURI    = "SCWS-Next-URI" // alias of X-Admin-Next-URI (3.4.2)
	HeaderTargetedApp    = "X-Admin-Targeted-Application"
	HeaderScriptStatus   = "X-Admin-Script-Status"
	HeaderResume         = "X-Admin-Resume"
	ProtocolValue        = "globalplatform-remote-admin/1.0"
	ContentTypeRAM       = "application/vnd.globalplatform.card-content-mgt;version=1.0"
	ContentTypeRAMResp   = "application/vnd.globalplatform.card-content-mgt-response;version=1.0"
	ContentTypeRFM       = "application/vnd.etsi.scp.command-data;version=1.0"
	ContentTypeRFMResp   = "application/vnd.etsi.scp.response-data;version=1.0"
	ScriptStatusOK       = "ok"
	ScriptStatusUnknown  = "unknown-application"
	ScriptStatusNotSD    = "not-a-security-domain"
	ScriptStatusSecurity = "security-error"
)

// ResponseContentType returns the Content-Type a card uses for the results
// of a script sent with the given command Content-Type.
func ResponseContentType(commandType string) string {
	if commandType == ContentTypeRFM {
		return ContentTypeRFMResp
	}
	return ContentTypeRAMResp
}
