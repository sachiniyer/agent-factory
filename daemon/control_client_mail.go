package daemon

// CallMail calls one mailbox route on the local daemon, starting it when
// needed. method is the route verb, for example "SendMail".
func CallMail(method string, req, resp any) error {
	if !mailMethods[method] {
		return errUnknownMailMethod(method)
	}
	return callDaemon(method, req, resp)
}

// CheckMail is deliberately absent: its bounded wait can hold a handler for
// up to 30 minutes, and the gob transport cannot cancel an in-flight call on
// disconnect — an abandoned wait would wake on the next send and mark mail
// handled into a dead socket. The CLI rides check over the HTTP socket
// instead (api/mail.go callMailRoute), so no caller may dial an
// uncancellable wait here.
var mailMethods = map[string]bool{
	"SendMail": true, "ListMail": true, "GetMail": true, "FinishDispatch": true,
}
